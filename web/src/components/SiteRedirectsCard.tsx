import { useState, type FormEvent } from "react";
import { ArrowRight, CornerDownRight, Globe, Pencil, Plus, Radio, Trash2 } from "lucide-react";
import { api, errorMessage } from "../api/client";
import { storeSite } from "../api/queries";
import type { Site, SiteRedirect } from "../api/types";
import { Button, Card, Field, Input, cx } from "./ui";

type RuleMode = "path" | "domain" | "proxy";

function inferMode(r: SiteRedirect): RuleMode {
  if (r.status === 200) return "proxy";
  if (r.host && (r.from === "/*" || r.from === "/")) return "domain";
  return "path";
}

function statusBadge(status: number): { label: string; cls: string } {
  if (status === 200) {
    return { label: "Live Proxy (200)", cls: "border-accent bg-accent-soft text-accent-text" };
  }
  if (status === 301 || status === 308) {
    return { label: `${status} Permanent`, cls: "border-ok-line bg-ok-soft text-ok" };
  }
  return { label: `${status} Temporary`, cls: "border-warn-line bg-warn-soft text-warn" };
}

/** Finds apex domains on this site that don't yet have a www -> apex redirect rule. */
function suggestWwwRedirects(site: Site, rules: SiteRedirect[]): { www: string; apex: string; needsDomain: boolean }[] {
  const out: { www: string; apex: string; needsDomain: boolean }[] = [];
  const domainSet = new Set(site.domains.map((d) => d.toLowerCase()));
  for (const d of site.domains) {
    const low = d.toLowerCase();
    // An apex domain like example.com (2 labels, or www. pair)
    const apex = low.startsWith("www.") ? low.slice(4) : low.split(".").length === 2 ? low : null;
    if (!apex) continue;
    const www = `www.${apex}`;
    if (out.some((x) => x.www === www)) continue;
    const alreadyHasRule = rules.some((r) => r.host.toLowerCase() === www);
    if (!alreadyHasRule) {
      out.push({ www, apex, needsDomain: !domainSet.has(www) });
    }
  }
  return out;
}

export function SiteRedirectsCard({ site }: { site: Site }) {
  const rules = site.redirects ?? [];
  const [adding, setAdding] = useState(false);
  const [editIndex, setEditIndex] = useState<number | null>(null);
  const [mode, setMode] = useState<RuleMode>("path");
  const [host, setHost] = useState("");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [status, setStatus] = useState<number>(302);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const wwwSuggestions = suggestWwwRedirects(site, rules);

  function openNew(initialMode: RuleMode) {
    setMode(initialMode);
    setEditIndex(null);
    setError(null);
    if (initialMode === "path") {
      setHost("");
      setFrom("/discord");
      setTo("");
      setStatus(302);
    } else if (initialMode === "domain") {
      const s = wwwSuggestions[0];
      setHost(s ? s.www : "");
      setFrom("/*");
      setTo(s ? `https://${s.apex}` : "");
      setStatus(301);
    } else {
      setHost("");
      setFrom("/*");
      setTo("127.0.0.1:5173");
      setStatus(200);
    }
    setAdding(true);
  }

  function openEdit(idx: number) {
    const r = rules[idx];
    if (!r) return;
    const m = inferMode(r);
    setMode(m);
    setHost(r.host);
    setFrom(r.from);
    setTo(r.to);
    setStatus(r.status);
    setEditIndex(idx);
    setError(null);
    setAdding(true);
  }

  function switchMode(m: RuleMode) {
    setMode(m);
    if (m === "proxy") {
      setStatus(200);
      if (!from || from === "/discord") setFrom("/*");
      setHost("");
    } else if (m === "domain") {
      setStatus(301);
      setFrom("/*");
      if (!host && wwwSuggestions[0]) {
        setHost(wwwSuggestions[0].www);
        if (!to) setTo(`https://${wwwSuggestions[0].apex}`);
      }
    } else {
      if (status === 200) setStatus(302);
      setHost("");
      if (from === "/*") setFrom("/discord");
    }
  }

  async function saveRules(nextRules: Omit<SiteRedirect, "id">[], extraDomain?: string) {
    setBusy(true);
    setError(null);
    try {
      if (extraDomain && !site.domains.some((d) => d.toLowerCase() === extraDomain.toLowerCase())) {
        await api.updateSite(site.name, { domains: [...site.domains, extraDomain] });
      }
      const updated = await api.setSiteRedirects(site.name, nextRules);
      storeSite(updated);
      setAdding(false);
      setEditIndex(null);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    const trimmedTo = to.trim();
    if (!trimmedTo) {
      setError(mode === "proxy" ? "Enter a local port or upstream URL, such as 127.0.0.1:5173." : "Enter a destination URL.");
      return;
    }
    if (mode === "domain" && !host.trim()) {
      setError("Enter the domain to redirect from, such as www.example.com.");
      return;
    }
    const entry: Omit<SiteRedirect, "id"> = {
      host: mode === "domain" ? host.trim() : "",
      from: mode === "domain" ? "/*" : from.trim() || "/*",
      to: trimmedTo,
      status: mode === "proxy" ? 200 : status,
    };
    const next = rules.map((r) => ({ host: r.host, from: r.from, to: r.to, status: r.status }));
    if (editIndex !== null && editIndex >= 0 && editIndex < next.length) {
      next[editIndex] = entry;
    } else {
      next.push(entry);
    }
    const extraDomain =
      mode === "domain" && entry.host && !site.domains.some((d) => d.toLowerCase() === entry.host.toLowerCase())
        ? entry.host
        : undefined;
    await saveRules(next, extraDomain);
  }

  async function handleDelete(idx: number) {
    if (busy) return;
    const next = rules
      .filter((_, i) => i !== idx)
      .map((r) => ({ host: r.host, from: r.from, to: r.to, status: r.status }));
    await saveRules(next);
  }

  async function quickAddWww(s: { www: string; apex: string; needsDomain: boolean }) {
    if (busy) return;
    const next = [
      ...rules.map((r) => ({ host: r.host, from: r.from, to: r.to, status: r.status })),
      { host: s.www, from: "/*", to: `https://${s.apex}`, status: 301 },
    ];
    await saveRules(next, s.needsDomain ? s.www : undefined);
  }

  return (
    <Card className="p-5 sm:p-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="text-[15px] font-semibold text-text">Redirects & port forwarding</h3>
          <p className="mt-0.5 text-[13.5px] text-muted">
            Redirect paths (like <code className="font-mono text-[12.5px] text-text">/docs</code>), redirect{" "}
            <code className="font-mono text-[12.5px] text-text">www</code> to your root domain, or reverse-proxy traffic live to a local dev port. Applied immediately without redeploying.
          </p>
        </div>
        {!adding && (
          <div className="flex flex-wrap items-center gap-2">
            <Button size="sm" variant="secondary" icon={<Plus aria-hidden className="size-3.5" />} onClick={() => openNew("path")}>
              Add redirect
            </Button>
            <Button size="sm" variant="secondary" icon={<Radio aria-hidden className="size-3.5" />} onClick={() => openNew("proxy")}>
              Forward to port
            </Button>
          </div>
        )}
      </div>

      {error && !adding && (
        <p className="mt-3 rounded-control border border-bad-line bg-bad-soft px-3 py-2 text-[13.5px] text-bad">{error}</p>
      )}

      {wwwSuggestions.length > 0 && !adding && (
        <div className="mt-4 flex flex-wrap items-center gap-2">
          {wwwSuggestions.map((s) => (
            <button
              key={s.www}
              type="button"
              disabled={busy}
              onClick={() => void quickAddWww(s)}
              className="inline-flex items-center gap-1.5 rounded-full border border-line bg-subtle px-3 py-1 text-[12.5px] font-medium text-text transition-colors hover:border-accent hover:bg-accent-soft hover:text-accent-text disabled:opacity-50"
            >
              <Plus aria-hidden className="size-3.5 text-accent-text" />
              <span>
                Redirect <span className="font-mono">{s.www}</span> → <span className="font-mono">{s.apex}</span> (301)
              </span>
            </button>
          ))}
        </div>
      )}

      {rules.length > 0 && (
        <ul className="mt-4 divide-y divide-line rounded-control border border-line bg-surface">
          {rules.map((r, idx) => {
            const badge = statusBadge(r.status);
            const sourceLabel = r.host ? `${r.host}${r.from === "/*" ? "" : r.from}` : r.from;
            return (
              <li key={r.id ?? idx} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5">
                <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2 text-[13.5px]">
                  <span className={cx("shrink-0 rounded-[5px] border px-2 py-0.5 text-[11.5px] font-semibold", badge.cls)}>
                    {badge.label}
                  </span>
                  <span className="truncate font-mono font-medium text-text">{sourceLabel}</span>
                  <ArrowRight aria-hidden className="size-3.5 shrink-0 text-faint" />
                  <span className="truncate font-mono text-muted">{r.to}</span>
                </div>
                <div className="flex shrink-0 items-center gap-1">
                  <Button
                    size="sm"
                    variant="ghost"
                    aria-label="Edit rule"
                    icon={<Pencil aria-hidden className="size-3.5 text-muted" />}
                    disabled={busy}
                    onClick={() => openEdit(idx)}
                  />
                  <Button
                    size="sm"
                    variant="ghost"
                    aria-label="Remove rule"
                    icon={<Trash2 aria-hidden className="size-3.5 text-bad" />}
                    disabled={busy}
                    onClick={() => void handleDelete(idx)}
                  />
                </div>
              </li>
            );
          })}
        </ul>
      )}

      {adding && (
        <form onSubmit={(e) => void handleSubmit(e)} className="mt-4 flex flex-col gap-4 rounded-control border border-line bg-subtle/40 p-4">
          <div className="flex flex-wrap gap-1.5">
            {(
              [
                { id: "path", label: "Path redirect (/docs → URL)", icon: CornerDownRight },
                { id: "domain", label: "Domain redirect (www → root)", icon: Globe },
                { id: "proxy", label: "Forward to local port (127.0.0.1:5173)", icon: Radio },
              ] as const
            ).map((tab) => {
              const Icon = tab.icon;
              const active = mode === tab.id;
              return (
                <button
                  key={tab.id}
                  type="button"
                  onClick={() => switchMode(tab.id)}
                  className={cx(
                    "inline-flex items-center gap-1.5 rounded-control border px-3 py-1.5 text-[12.5px] font-medium transition-colors",
                    active
                      ? "border-accent bg-accent-soft text-accent-text"
                      : "border-line bg-surface text-muted hover:text-text",
                  )}
                >
                  <Icon aria-hidden className="size-3.5" />
                  {tab.label}
                </button>
              );
            })}
          </div>

          {error && (
            <p className="rounded-control border border-bad-line bg-bad-soft px-3 py-2 text-[13.5px] text-bad">{error}</p>
          )}

          {mode === "path" && (
            <div className="grid gap-4 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)_11rem]">
              <Field label="From path" hint="e.g. /docs or /old/*">
                {(p) => (
                  <Input
                    {...p}
                    mono
                    autoFocus
                    placeholder="/docs"
                    value={from}
                    onChange={(e) => setFrom(e.target.value)}
                  />
                )}
              </Field>
              <Field label="Redirect to URL" hint="Full URL or path on this site">
                {(p) => (
                  <Input
                    {...p}
                    mono
                    placeholder="https://docs.example.com"
                    value={to}
                    onChange={(e) => setTo(e.target.value)}
                  />
                )}
              </Field>
              <Field label="Redirect type">
                {(p) => (
                  <select
                    {...p}
                    value={String(status)}
                    onChange={(e) => setStatus(Number(e.target.value))}
                    className="h-10 w-full rounded-control border border-line-strong bg-surface px-3 text-[14px] text-text focus:border-accent focus:outline-none"
                  >
                    <option value="302">302 Temporary</option>
                    <option value="301">301 Permanent</option>
                  </select>
                )}
              </Field>
            </div>
          )}

          {mode === "domain" && (
            <div className="grid gap-4 sm:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_11rem]">
              <Field label="From domain" hint="Automatically added to site domains if needed">
                {(p) => (
                  <Input
                    {...p}
                    mono
                    autoFocus
                    placeholder="www.example.com"
                    value={host}
                    onChange={(e) => setHost(e.target.value)}
                  />
                )}
              </Field>
              <Field label="To domain / URL" hint="Path & query string ({uri}) are preserved">
                {(p) => (
                  <Input
                    {...p}
                    mono
                    placeholder="https://example.com"
                    value={to}
                    onChange={(e) => setTo(e.target.value)}
                  />
                )}
              </Field>
              <Field label="Redirect type">
                {(p) => (
                  <select
                    {...p}
                    value={String(status)}
                    onChange={(e) => setStatus(Number(e.target.value))}
                    className="h-10 w-full rounded-control border border-line-strong bg-surface px-3 text-[14px] text-text focus:border-accent focus:outline-none"
                  >
                    <option value="301">301 Permanent</option>
                    <option value="302">302 Temporary</option>
                  </select>
                )}
              </Field>
            </div>
          )}

          {mode === "proxy" && (
            <div className="grid gap-4 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)]">
              <Field label="Local port or upstream address" hint="e.g. 5173, 127.0.0.1:5173, or http://127.0.0.1:5173">
                {(p) => (
                  <Input
                    {...p}
                    mono
                    autoFocus
                    placeholder="127.0.0.1:5173"
                    value={to}
                    onChange={(e) => setTo(e.target.value)}
                  />
                )}
              </Field>
              <Field label="Match path" hint="Use /* to forward the entire site to this port">
                {(p) => (
                  <Input
                    {...p}
                    mono
                    placeholder="/*"
                    value={from}
                    onChange={(e) => setFrom(e.target.value)}
                  />
                )}
              </Field>
            </div>
          )}

          <div className="flex items-center justify-end gap-2">
            <Button
              variant="secondary"
              size="sm"
              disabled={busy}
              onClick={() => {
                setAdding(false);
                setEditIndex(null);
                setError(null);
              }}
            >
              Cancel
            </Button>
            <Button type="submit" variant="primary" size="sm" busy={busy}>
              {editIndex !== null ? "Save rule" : "Add rule"}
            </Button>
          </div>
        </form>
      )}
    </Card>
  );
}
