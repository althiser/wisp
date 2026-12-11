import { useEffect, useState } from "react";
import { Cloud, Lock } from "lucide-react";
import { useCloudflare, useHttps } from "../api/queries";
import { Card, cx } from "../components/ui";
import { HttpsSettings } from "../components/HttpsSettings";
import { CloudflareSettings } from "./CloudflareSettings";

type InternetTab = "tunnel" | "https";

/** Settings → Internet: unified tabbed card for Cloudflare Tunnel & Direct HTTPS. */
export function InternetSettings() {
  const cf = useCloudflare();
  const https = useHttps();
  const [tab, setTab] = useState<InternetTab>("tunnel");
  const [userPicked, setUserPicked] = useState(false);

  const cfState = cf.data?.state;
  const tunnelActive = !!cfState && cfState !== "off";
  const httpsActive = !!https.data?.enabled;

  // Smart default: if only Direct HTTPS is configured, select it automatically.
  useEffect(() => {
    if (userPicked || !cf.data || !https.data) return;
    if (!tunnelActive && httpsActive) setTab("https");
    else if (tunnelActive && !httpsActive) setTab("tunnel");
  }, [userPicked, cf.data, https.data, tunnelActive, httpsActive]);

  // Support scrolling from a site's "Open Settings, Internet" link.
  useEffect(() => {
    if ((cf.data || https.data) && window.location.hash === "#internet") {
      document.getElementById("internet")?.scrollIntoView({ block: "start" });
    }
  }, [cf.data, https.data]);

  const tunnelPill = getTunnelPill(cfState);
  const httpsPill = getHttpsPill(https.data?.enabled, https.data?.listening);

  return (
    <Card className="overflow-hidden p-0">
      <div role="tablist" aria-label="Internet connection method" className="grid grid-cols-2 border-b border-line bg-subtle/50">
        <button
          type="button"
          role="tab"
          aria-selected={tab === "tunnel"}
          aria-controls="internet-panel-tunnel"
          onClick={() => {
            setUserPicked(true);
            setTab("tunnel");
          }}
          className={cx(
            "relative flex items-center justify-between gap-2 border-r border-line px-4 py-3 text-left transition-colors",
            tab === "tunnel" ? "bg-surface text-text" : "text-muted hover:text-text",
          )}
        >
          <span className="flex min-w-0 items-center gap-2">
            <Cloud aria-hidden className="size-4 shrink-0" />
            <span className="truncate text-[13.5px] font-semibold sm:text-[14px]">Cloudflare Tunnel</span>
          </span>
          <TabPill tone={tunnelPill.tone} label={tunnelPill.label} />
          {tab === "tunnel" && <span aria-hidden className="absolute right-0 bottom-[-1px] left-0 h-[2px] bg-accent" />}
        </button>

        <button
          type="button"
          role="tab"
          aria-selected={tab === "https"}
          aria-controls="internet-panel-https"
          onClick={() => {
            setUserPicked(true);
            setTab("https");
          }}
          className={cx(
            "relative flex items-center justify-between gap-2 px-4 py-3 text-left transition-colors",
            tab === "https" ? "bg-surface text-text" : "text-muted hover:text-text",
          )}
        >
          <span className="flex min-w-0 items-center gap-2">
            <Lock aria-hidden className="size-4 shrink-0" />
            <span className="truncate text-[13.5px] font-semibold sm:text-[14px]">Direct HTTPS</span>
          </span>
          <TabPill tone={httpsPill.tone} label={httpsPill.label} />
          {tab === "https" && <span aria-hidden className="absolute right-0 bottom-[-1px] left-0 h-[2px] bg-accent" />}
        </button>
      </div>

      <div id="internet-panel-tunnel" role="tabpanel" hidden={tab !== "tunnel"}>
        {tab === "tunnel" && <CloudflareSettings />}
      </div>
      <div id="internet-panel-https" role="tabpanel" hidden={tab !== "https"}>
        {tab === "https" && <HttpsSettings />}
      </div>
    </Card>
  );
}

type PillTone = "ok" | "busy" | "bad" | "idle";

function getTunnelPill(state: string | undefined): { tone: PillTone; label: string } {
  switch (state) {
    case "connected":
      return { tone: "ok", label: "Connected" };
    case "installing":
    case "creating":
    case "starting":
    case "signing_in":
    case "reconnecting":
      return { tone: "busy", label: state === "reconnecting" ? "Reconnecting" : "Setting up" };
    case "failed":
    case "crashed":
      return { tone: "bad", label: state === "crashed" ? "Stopped" : "Error" };
    default:
      return { tone: "idle", label: "Off" };
  }
}

function getHttpsPill(enabled: boolean | undefined, listening: boolean | undefined): { tone: PillTone; label: string } {
  if (!enabled) return { tone: "idle", label: "Off" };
  if (listening) return { tone: "ok", label: "On" };
  return { tone: "bad", label: "Error" };
}

function TabPill({ tone, label }: { tone: PillTone; label: string }) {
  return (
    <span
      className={cx(
        "inline-flex shrink-0 items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11.5px] font-medium",
        tone === "ok" && "border-ok/30 bg-ok-soft text-ok",
        tone === "busy" && "border-accent/30 bg-accent-soft text-accent-text",
        tone === "bad" && "border-bad-line bg-bad-soft text-bad",
        tone === "idle" && "border-line bg-surface text-muted",
      )}
    >
      {tone !== "idle" && (
        <span
          aria-hidden
          className={cx(
            "size-[6px] rounded-full",
            tone === "ok" && "bg-ok-dot",
            tone === "busy" && "bg-accent ns-pulse",
            tone === "bad" && "bg-bad",
          )}
        />
      )}
      {label}
    </span>
  );
}
