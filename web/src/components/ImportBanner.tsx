import { useState } from "react";
import { Link, useLocation } from "wouter";
import { api, errorMessage } from "../api/client";
import { keys, storeImport, useImport } from "../api/queries";
import { useQuery } from "../api/store";
import type { Deploy, Site } from "../api/types";
import { displayUrl } from "../lib/format";
import { ImportActions, importCardShown, importSourceName, importStuck, isIIS, stepName } from "./ImportParts";
import { deployCause, lowerFirst } from "./Suggestions";
import { Button, cx } from "./ui";

// "Got it" on the propagation tip is remembered per browser.
function readFlag(key: string): boolean {
  try {
    return localStorage.getItem(key) === "1";
  } catch {
    return false;
  }
}
function writeFlag(key: string) {
  try {
    localStorage.setItem(key, "1");
  } catch {
    // Not remembered: the tip shows again next time.
  }
}

/** The deploy (by ID) when there is one to read, else nothing. */
function useDeployIf(site: string, id: string | null) {
  return useQuery<Deploy>(id ? keys.deploy(id) : null, () => api.deployById(site, id!));
}

/**
 * The site page's import banner while NextServer keeps the site's import:
 * where it stands, the reason once when it stopped, and one link to where
 * the detail is (SPEC section 25). The steps and the actions sit in a card
 * on the site's Overview; only Switched over keeps its actions here. On the
 * page of one of the import's deploys the deploy's own strip takes over.
 */
export function ImportBanner({ site }: { site: Site }) {
  const summary = site.import!;
  const full = useImport(summary.id);
  const imp = full.data ?? null;
  const [loc, navigate] = useLocation();
  const state = summary.state;
  const step = stepName(imp, summary.step);
  const stuck = importStuck(state);
  const from = importSourceName(summary);
  const iis = isIIS(summary);
  const onOverview = loc === "/" || loc === "";
  // The page of a deploy that is part of this import shows its own strip.
  const deployPage = /^\/deploys\/([^/]+)$/.exec(loc)?.[1] ?? null;
  const shown = useDeployIf(site.name, deployPage).data;
  // A failed deploy step: its deploy says the cause.
  const failedDeployId =
    state === "import_failed" && summary.step === "deploy" ? (imp?.steps.find((s) => s.name === "deploy" && s.status === "failed")?.deployId ?? null) : null;
  const failedDeploy = useDeployIf(site.name, failedDeployId).data;

  let title: string;
  let line: string | null = null;
  let link: { href: string; label: string } | null = null;
  const toSteps = onOverview || state === "switched" ? null : { href: "/", label: "See the steps" };
  switch (state) {
    case "importing":
      title = `Importing from ${from}`;
      line = step ? `${step}…` : null;
      link = toSteps;
      break;
    case "import_failed": {
      const cause = failedDeploy ? deployCause(failedDeploy) : null;
      title = step ? `${step} failed` : `The import from ${from} stopped`;
      line = cause ? lowerFirst(cause) : (summary.error?.message ?? null);
      link =
        failedDeployId && summary.error?.code === "deploy_failed"
          ? { href: `/deploys/${encodeURIComponent(failedDeployId)}`, label: "Open the deploy" }
          : toSteps;
      break;
    }
    case "imported":
      title = `Running beside ${from} on ${displayUrl(site.localUrl)}.`;
      line = "Check it, then Switch over.";
      link = onOverview ? null : { href: "/", label: "Switch over" };
      break;
    case "switching":
      title = `Switching over from ${from}`;
      line = step ? `${step}…` : null;
      link = toSteps;
      break;
    case "switching_back":
      title = `Switching back to ${from}`;
      line = step ? `${step}…` : null;
      link = toSteps;
      break;
    case "port_busy":
      title = iis ? "Switch over is waiting for a port" : "Switch over is waiting for the sites port";
      line = summary.error?.message ?? null;
      link = toSteps;
      break;
    case "switch_failed":
      title = step ? `Switch over failed at ${step}` : "Switch over stopped";
      line = summary.error?.message ? lowerFirst(summary.error.message) : null;
      link = toSteps;
      break;
    case "switch_back_failed":
      title = step ? `Switch back failed at ${step}` : "Switch back stopped";
      line = summary.error?.message ? lowerFirst(summary.error.message) : null;
      link = toSteps;
      break;
    case "switched":
      title = `Switched over from ${from}.`;
      line = iis ? "NextServer serves this site now; its IIS site and PM2 app are stopped." : "NextServer serves this site now; its Docker containers are stopped.";
      break;
    default:
      title = `Import from ${from}`;
      line = summary.error?.message ?? null;
  }

  const switched = state === "switched";
  const hints = switched ? (imp?.switch?.hints ?? []) : [];
  const repointed = switched ? (imp?.switch?.dns ?? []).filter((d) => d.repointed && !d.restored) : [];
  const checks = switched ? (imp?.switch?.checks ?? []) : [];
  const failed = checks.filter((c) => !c.ok);
  const warning = switched && failed.length > 0;
  if (warning) {
    title = failed.length === 1 ? `Switched over, but ${failed[0]!.hostname} doesn't reach NextServer.` : "Switched over, but some domains don't reach NextServer.";
    line = `Visitors may get an error page. Check again in a minute, or Switch back to ${from}.`;
  }
  // The propagation tip (SPEC section 16) after a switch that moved a name through Cloudflare.
  const tipKey = `ns.switchTip.${summary.id}`;
  const [tipGone, setTipGone] = useState(() => readFlag(tipKey));
  const showTip = switched && !iis && !warning && !tipGone && (checks.length > 0 || repointed.length > 0);
  const [checking, setChecking] = useState(false);
  const [checkError, setCheckError] = useState<string | null>(null);

  async function checkAgain() {
    setChecking(true);
    setCheckError(null);
    try {
      storeImport(await api.checkImport(summary.id));
    } catch (e) {
      setCheckError(errorMessage(e));
    } finally {
      setChecking(false);
    }
  }

  if (deployPage && shown?.importId === summary.id) return null;
  const alert = stuck || warning;
  return (
    <section
      aria-label={`Import from ${from}`}
      role={alert ? "alert" : undefined}
      className={cx(
        "mt-6 flex flex-col gap-3 rounded-card border px-4 py-3.5 ns-fade-in sm:px-5",
        alert ? "border-bad-line bg-bad-soft" : "border-line bg-accent-soft",
      )}
    >
      <div className="flex flex-col gap-1 sm:flex-row sm:items-baseline sm:justify-between sm:gap-6">
        {stuck && line ? (
          // "Build and start failed: the app couldn't reach …" — the reason, once.
          <p className="text-[14.5px] text-text">
            <span className="font-medium text-bad">{title}:</span> {line}
          </p>
        ) : (
          <div className="flex flex-col gap-0.5">
            <p className={cx("text-[14.5px] font-medium", alert ? "text-bad" : "text-text")}>{title}</p>
            {line && <p className="text-[14px] text-text">{line}</p>}
          </div>
        )}
        {link && (
          <Link href={link.href} className="shrink-0 text-sm font-medium text-accent-text hover:underline">
            {link.label}
          </Link>
        )}
      </div>

      {warning && (
        <div className="flex flex-col gap-2">
          <ul className="flex flex-col gap-1">
            {failed.map((c) => (
              <li key={c.hostname} className="rounded-control border border-bad-line bg-surface px-3 py-2 text-[14px]">
                <span className="font-medium text-text">{c.hostname}</span>: {c.message ?? "It didn't reach NextServer."}
                {c.details && <span className="block text-[12.5px] text-muted">{c.details}</span>}
              </li>
            ))}
          </ul>
          <div className="flex flex-wrap items-center gap-2">
            <Button size="sm" variant="primary" busy={checking} onClick={() => void checkAgain()}>
              Check again
            </Button>
            {checkError && (
              <p role="alert" className="text-[13.5px] font-medium text-bad">
                {checkError}
              </p>
            )}
          </div>
        </div>
      )}

      {showTip && (
        <div className="flex flex-col gap-2 rounded-control border border-line bg-surface px-3 py-2.5 text-[13px] text-muted sm:flex-row sm:items-center sm:justify-between">
          <p role="status">
            Live. Other devices can take up to a minute to see the change. If a browser still shows an old page or error, refresh it, or on Windows run{" "}
            <code className="font-mono text-[12.5px] text-text">ipconfig /flushdns</code>.
          </p>
          <Button
            size="sm"
            variant="ghost"
            className="shrink-0"
            onClick={() => {
              writeFlag(tipKey);
              setTipGone(true);
            }}
          >
            Got it
          </Button>
        </div>
      )}

      {repointed.length > 0 && (
        <ul className="flex flex-col gap-0.5 text-[13.5px] text-muted">
          {repointed.map((d) =>
            d.wildcard ? (
              <li key={d.hostname}>
                <span className="font-medium text-text">{d.hostname}</span> has its own record on NextServer's tunnel now; before, only{" "}
                <span className="font-mono text-[12.5px]">{d.wildcard}</span> covered it. Switch back removes that record and leaves the wildcard as it is.
              </li>
            ) : (
              <li key={d.hostname}>
                <span className="font-medium text-text">{d.hostname}</span> now points at NextServer's tunnel in Cloudflare.
              </li>
            ),
          )}
        </ul>
      )}

      {hints.length > 0 && (
        <div className="flex flex-col gap-1">
          <p className="text-[13px] font-medium text-muted">{hints.length === 1 ? "One change to make" : "Changes to make"}</p>
          <ul className="flex flex-col gap-1">
            {hints.map((h) => (
              <li key={h} className="rounded-control border border-line bg-surface px-3 py-2 text-[14px]">
                {h}
              </li>
            ))}
          </ul>
        </div>
      )}

      {!importCardShown(state) && (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          <ImportActions summary={summary} imp={imp} site={site.name} localUrl={site.localUrl} onRemoved={() => navigate("~/")} />
        </div>
      )}
    </section>
  );
}
