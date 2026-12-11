// Suggestions read from a failed deploy's log or a crashed process's last
// output (SPEC section 21, "Suggestions from the log"): the matched line,
// one sentence, one action. Nothing is applied without the user's click.

import { useState } from "react";
import { useLocation } from "wouter";
import { api, errorMessage } from "../api/client";
import { storeDeploy, storeSite } from "../api/queries";
import type { Deploy, Site, Suggestion } from "../api/types";
import { Button, ButtonLink, cx } from "./ui";

/** The sentence that says why a deploy failed: its first suggestion, else its error message. */
export function deployCause(d: Deploy): string | null {
  if (d.status !== "failed" || !d.error) return null;
  return d.error.suggestions?.[0]?.message ?? d.error.message;
}

/** "The app couldn't…" → "the app couldn't…", to follow "Build and start failed: ". */
export function lowerFirst(s: string): string {
  return /^[A-Z][a-z]/.test(s) ? s[0]!.toLowerCase() + s.slice(1) : s;
}

export function SuggestionList({ site, suggestions, className }: { site: Site; suggestions: Suggestion[]; className?: string }) {
  if (suggestions.length === 0) return null;
  return (
    <ul className={cx("flex flex-col gap-2", className)} aria-label="Suggestions">
      {suggestions.map((s, i) => (
        <SuggestionItem key={`${s.code}-${i}`} site={site} s={s} />
      ))}
    </ul>
  );
}

function SuggestionItem({ site, s }: { site: Site; s: Suggestion }) {
  return (
    <li className="flex flex-col gap-2 rounded-control border border-line bg-surface px-3.5 py-3 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
      <div className="min-w-0">
        {s.line && <p className="break-all font-mono text-[12.5px] text-bad">{s.line}</p>}
        <p className="mt-1 text-[14px] text-text">{s.message}</p>
      </div>
      <div className="flex shrink-0 gap-2">
        <SuggestionAction site={site} s={s} />
      </div>
    </li>
  );
}

function SuggestionAction({ site, s }: { site: Site; s: Suggestion }) {
  const [, navigate] = useLocation();
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const base = `~/sites/${encodeURIComponent(site.name)}`;
  switch (s.action) {
    case "open_setting":
      return (
        <ButtonLink size="sm" href={`${base}/environment${s.setting ? `?key=${encodeURIComponent(s.setting)}` : ""}`}>
          Open the setting
        </ButtonLink>
      );
    case "requirements":
      return (
        <ButtonLink size="sm" href={`${base}#requirements`}>
          {s.extension ? "See what the database needs" : "See what the app needs"}
        </ButtonLink>
      );
    case "build_settings":
    case "node_version":
      return (
        <ButtonLink size="sm" href={`${base}/settings`}>
          {s.action === "node_version" ? (s.node ? `Use Node ${s.node}` : "Change the Node version") : "Edit the build command"}
        </ButtonLink>
      );
    case "use_docker_command": {
      if (done) {
        return (
          <Button
            size="sm"
            variant="primary"
            busy={busy}
            onClick={async () => {
              setBusy(true);
              setError(null);
              try {
                const r = await api.deploy(site.name);
                storeSite(r.site);
                storeDeploy(r.deploy);
                navigate(`${base}/deploys/${r.deploy.id}`);
              } catch (e) {
                setError(errorMessage(e));
                setBusy(false);
              }
            }}
          >
            Deploy again
          </Button>
        );
      }
      return (
        <div className="flex flex-col items-end gap-1">
          <Button
            size="sm"
            variant="primary"
            busy={busy}
            onClick={async () => {
              setBusy(true);
              setError(null);
              try {
                storeSite(await api.updateSite(site.name, { config: { buildCommand: s.command } }));
                setDone(true);
              } catch (e) {
                setError(errorMessage(e));
              } finally {
                setBusy(false);
              }
            }}
          >
            Use Docker's command
          </Button>
          {error && (
            <p role="alert" className="text-[13px] text-bad">
              {error}
            </p>
          )}
        </div>
      );
    }
    default:
      return null;
  }
}
