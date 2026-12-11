import { useState, type ReactNode } from "react";
import { ArrowUpRight, CircleCheck, Eraser, Globe, Info, RotateCw, X } from "lucide-react";
import { api } from "../api/client";
import { storeCloudflare, storePublicHost, useCloudflare, useOddProxyPort, usePublicHosts } from "../api/queries";
import type { Cloudflare, CoveredBy, PublicHost } from "../api/types";
import { Button, ButtonLink, StatusLabel } from "./ui";
import { Dialog, Disclosure } from "./overlay";
import { useAction } from "../lib/useAction";
import type { Tone } from "../lib/status";
import { ProblemNote, SignIn } from "../pages/CloudflareSettings";

/**
 * Under a site's domains: route each one through Cloudflare (SPEC section
 * 16). A name that isn't under a connected domain offers "Route through
 * Cloudflare" too: it explains, and can start the Cloudflare sign-in right
 * here (the name is routed once the domain it is under is connected).
 * A name that isn't routed says what answers for it at Cloudflare now.
 */
export function PublicHosts({ site }: { site: string }) {
  const hosts = usePublicHosts(site);
  const cf = useCloudflare();
  const oddPort = useOddProxyPort();
  const list = hosts.data ?? [];
  if (list.length === 0 || !cf.data) return null;
  const localOnly = list.some((h) => h.state === "none" || h.state === "available");
  return (
    <div className="mt-4 border-t border-line">
      <ul className="flex flex-col divide-y divide-line" aria-label="On the internet">
        {list.map((h) => (
          <Row key={h.hostname} site={site} h={h} c={cf.data!} />
        ))}
      </ul>
      {oddPort !== null && localOnly && (
        <p className="pt-2 text-[13px] text-muted">
          Port {oddPort} is only for this PC and your network. Once a domain is public, visitors use https://domain without a port.
        </p>
      )}
    </div>
  );
}

const busyLabel: Partial<Record<PublicHost["state"], string>> = {
  creating: "Routing through Cloudflare…",
  checking: "Checking that NextServer answers…",
  removing: "Removing from Cloudflare…",
};

/** "Right now *.example.com sends this name to tunnel ARO-01 Server (http://localhost:3000)." */
export function coveredLine(c: CoveredBy): ReactNode {
  const rec = c.wildcard ? (
    <span className="font-mono text-[12.5px] break-all">{c.name}</span>
  ) : (
    <>its {c.type} record</>
  );
  let to: ReactNode;
  if (c.thisTunnel) to = "this PC's tunnel";
  else if (c.tunnel) {
    to = c.tunnel.name ? <>tunnel {c.tunnel.name}</> : "another Cloudflare tunnel";
    if (c.tunnel.service) to = <>{to} ({c.tunnel.service})</>;
  } else to = <span className="font-mono text-[12.5px] break-all">{c.content}</span>;
  return (
    <>
      Right now {rec} sends this name to {to}.
    </>
  );
}

/** What "Route through Cloudflare" does: shown under the row by the ⓘ button. */
function RouteInfo({ hostname }: { hostname: string }) {
  return (
    <p role="note" className="mt-2 rounded-control border border-line bg-subtle/50 px-3 py-2.5 text-[13px] text-muted">
      Creates a DNS record at Cloudflare that sends <span className="font-medium text-text break-all">{hostname}</span> to this PC's tunnel. Cloudflare handles
      HTTPS, and your router needs no open ports. Without it the site still answers this name, but only for requests that already reach this PC (this PC itself,
      your network, or your own DNS and port forwarding).
    </p>
  );
}

const liveKey = (h: PublicHost) => `ns.liveTip.${h.hostname}.${h.createdAt ?? ""}`;
function liveSeen(h: PublicHost): boolean {
  try {
    return localStorage.getItem(liveKey(h)) === "1";
  } catch {
    return false;
  }
}

const tipKey = (zone: string) => `ns.httpsTip.${zone}`;
function tipDismissed(zone: string): boolean {
  try {
    return localStorage.getItem(tipKey(zone)) === "1";
  } catch {
    return false;
  }
}

/** True when hostname is two or more levels under domain (e.g. a.b.example.com under example.com). */
function isDeepSubdomain(hostname: string, domain: string | null): boolean {
  if (!domain) return false;
  const suffix = `.${domain}`;
  if (!hostname.endsWith(suffix)) return false;
  return hostname.slice(0, -suffix.length).includes(".");
}

function Row({ site, h, c }: { site: string; h: PublicHost; c: Cloudflare }) {
  const act = useAction();
  const [confirming, setConfirming] = useState(false);
  const [explain, setExplain] = useState(false);
  const [tipGone, setTipGone] = useState(() => (h.domain ? tipDismissed(h.domain) : true));
  const [liveGone, setLiveGone] = useState(() => liveSeen(h));
  const [infoOpen, setInfoOpen] = useState(false);
  const [purgedAt, setPurgedAt] = useState<number | null>(null);
  const dismissLive = () => {
    try {
      localStorage.setItem(liveKey(h), "1");
    } catch {
      // Private window: it shows again while the server still says so.
    }
    setLiveGone(true);
  };
  const put = (p: PublicHost) => {
    storePublicHost(site, p);
    if (p.state === "conflict") setConfirming(true);
  };
  const make = (confirm?: string) => void act.run("make", async () => put(await api.makePublic(site, h.hostname, confirm)));
  const remove = () => void act.run("remove", async () => put(await api.removePublic(site, h.hostname)));
  const check = () => void act.run("check", async () => put(await api.checkPublic(site, h.hostname)));
  const purge = () =>
    void act.run("purge", async () => {
      await api.purgePublicCache(site, h.hostname);
      setPurgedAt(Date.now());
    });
  const connect = () => void act.run("connect", async () => storeCloudflare(await api.connectCloudflare({ site, hostname: h.hostname })));
  const dismissTip = () => {
    try {
      localStorage.setItem(tipKey(h.domain!), "1");
    } catch {
      // Private window: it shows again next time.
    }
    setTipGone(true);
  };

  // A sign-in started from this row, or one that connects a domain again
  // for this row's failure, is shown here with its link and QR code.
  const signInHere = !!c.signIn && (c.signIn.hostname === h.hostname || (!!c.signIn.domain && c.signIn.domain === h.error?.domain));

  let status: { tone: Tone; label: string } | null = null;
  let actions: ReactNode = null;
  let below: ReactNode = null;
  const removeBtn = (
    <Button size="sm" variant="ghost" icon={<X aria-hidden className="size-4" />} busy={act.busy === "remove"} onClick={remove}>
      Remove from Cloudflare
    </Button>
  );
  const info = (
    <Button
      size="sm"
      variant="ghost"
      icon={<Info aria-hidden className="size-4" />}
      aria-expanded={infoOpen}
      aria-label="What does Route through Cloudflare do?"
      onClick={() => setInfoOpen((o) => !o)}
    />
  );
  switch (h.state) {
    case "none": {
      if (!signInHere && !explain && !h.error) {
        status = { tone: "idle", label: "Not routed: works only for requests that reach this PC" };
        actions = (
          <>
            <Button size="sm" variant="ghost" icon={<Globe aria-hidden className="size-4" />} onClick={() => setExplain(true)}>
              Route through Cloudflare
            </Button>
            {info}
          </>
        );
        break;
      }
      const byToken = c.method === "token";
      const canSignIn = !byToken && !["installing", "creating"].includes(c.state);
      below = (
        <div className="mt-2 flex flex-col gap-2 text-[13.5px]">
          {h.error ? (
            <ProblemNote problem={h.error} compact />
          ) : (
            <p className="text-muted">
              {byToken ? (
                <>
                  <span className="break-all">{h.hostname}</span> isn't under a domain your Cloudflare API token can use.
                </>
              ) : (
                <>
                  <span className="break-all">{h.hostname}</span> isn't under a domain connected to Cloudflare yet.
                </>
              )}
            </p>
          )}
          {canSignIn && !signInHere && (
            <div className="flex flex-wrap items-center gap-2">
              <Button size="sm" variant="primary" icon={<Globe aria-hidden className="size-4" />} busy={act.busy === "connect"} onClick={connect}>
                Connect a Cloudflare domain
              </Button>
              {!h.error && (
                <Button size="sm" variant="ghost" onClick={() => setExplain(false)}>
                  Not now
                </Button>
              )}
            </div>
          )}
        </div>
      );
      break;
    }
    case "available":
      status = { tone: "idle", label: "Not routed: works only for requests that reach this PC" };
      actions = (
        <>
          <Button size="sm" icon={<Globe aria-hidden className="size-4" />} busy={act.busy === "make"} onClick={() => make()}>
            Route through Cloudflare
          </Button>
          {info}
        </>
      );
      break;
    case "conflict":
      status = { tone: "bad", label: "Another DNS record already uses this name" };
      actions = (
        <Button size="sm" onClick={() => setConfirming(true)}>
          Review
        </Button>
      );
      break;
    case "creating":
    case "checking":
    case "removing":
      status = { tone: "busy", label: busyLabel[h.state]! };
      break;
    case "public":
      status = { tone: "ok", label: "Live through Cloudflare" };
      actions = (
        <>
          <Button size="sm" variant="secondary" icon={<Eraser aria-hidden className="size-3.5" />} busy={act.busy === "purge"} onClick={purge}>
            Purge cache
          </Button>
          {removeBtn}
        </>
      );
      break;
    case "unreachable": {
      const tlsFailure = h.error?.code === "deep_subdomain" || h.error?.code === "tls_error";
      status = {
        tone: h.error && h.error.code !== "unreachable" ? "bad" : "busy",
        label: tlsFailure
          ? "Routed, but Cloudflare has no HTTPS certificate for this name"
          : "Routed, but NextServer isn't answering through Cloudflare",
      };
      actions = (
        <>
          <Button size="sm" icon={<RotateCw aria-hidden className="size-4" />} busy={act.busy === "check"} onClick={check}>
            Check again
          </Button>
          {removeBtn}
        </>
      );
      break;
    }
    case "failed":
      status = { tone: "bad", label: "Couldn't route through Cloudflare" };
      actions = (
        <>
          <Button size="sm" busy={act.busy === "make"} onClick={() => make()}>
            Try again
          </Button>
          <Button size="sm" variant="ghost" icon={<X aria-hidden className="size-4" />} busy={act.busy === "remove"} onClick={remove} aria-label={`Dismiss the failure for ${h.hostname}`}>
            Dismiss
          </Button>
        </>
      );
      if (h.error) below = <div className="mt-2"><ProblemNote problem={h.error} compact /></div>;
      break;
  }
  const detail = h.state === "unreachable" ? h.error?.message : null;
  const detailRaw = h.state === "unreachable" ? h.error?.details : null;
  const covered = h.state === "available" && h.coveredBy ? coveredLine(h.coveredBy) : null;
  const deepSub = h.state === "available" && isDeepSubdomain(h.hostname, h.domain);
  const showLive = h.state === "public" && h.liveTip && !liveGone;
  const showTip = (h.state === "public" || h.state === "unreachable") && h.httpsTip && !!h.httpsSettingsUrl && !!h.domain && !tipGone;

  return (
    <li className="py-3">
      <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
        <div className="min-w-0">
          <p className="flex flex-wrap items-center gap-x-3 gap-y-1">
            {h.state === "public" ? (
              <a href={`https://${h.hostname}`} target="_blank" rel="noopener noreferrer" className="font-mono text-[13.5px] break-all text-accent-text hover:underline">
                https://{h.hostname}
              </a>
            ) : (
              <span className="font-mono text-[13.5px] break-all">{h.hostname}</span>
            )}
            {status && <StatusLabel tone={status.tone} className="text-[13px]">{status.label}</StatusLabel>}
          </p>
          {detail && <p className="mt-1 text-[13px] text-muted">{detail}</p>}
          {detailRaw && (
            <div className="mt-1.5">
              <Disclosure label="Details">
                <pre className="max-h-48 overflow-auto rounded-control border border-line bg-subtle/60 p-3 font-mono text-[12px] whitespace-pre-wrap break-all text-muted">
                  {detailRaw}
                </pre>
              </Disclosure>
            </div>
          )}
          {covered && <p className="mt-1 text-[13px] text-muted">{covered}</p>}
          {deepSub && (
            <p className="mt-1 text-[13px] text-muted">
              Cloudflare's free SSL only covers one subdomain level under {h.domain}. Multi-level subdomains require Cloudflare's Advanced Certificate Manager.
            </p>
          )}
          {purgedAt && !act.error && (
            <p role="status" className="mt-1 flex items-center gap-1.5 text-[13px] text-ok ns-fade-in">
              <CircleCheck aria-hidden className="size-3.5 shrink-0" />
              Purged Cloudflare cache for {h.hostname}.
            </p>
          )}
          {act.error && <p role="alert" className="mt-1 text-[13px] text-bad">{act.error.message}</p>}
        </div>
        {actions && <div className="flex shrink-0 flex-wrap items-center gap-2">{actions}</div>}
      </div>
      {infoOpen && (h.state === "available" || h.state === "none") && <RouteInfo hostname={h.hostname} />}
      {below}
      {signInHere && (
        <div className="mt-3 rounded-card border border-line bg-subtle/50 p-4">
          <SignIn c={c} />
        </div>
      )}
      {showLive && (
        <div className="mt-2 flex flex-col gap-2 rounded-control border border-line bg-subtle/50 px-3 py-2.5 text-[13px] text-muted sm:flex-row sm:items-center sm:justify-between">
          <p role="status">
            Live. Other devices can take up to a minute to see the change. If a browser still shows an old page or error, refresh it, or on Windows run{" "}
            <code className="font-mono text-[12.5px] text-text">ipconfig /flushdns</code>.
          </p>
          <Button size="sm" variant="ghost" className="shrink-0" onClick={dismissLive}>
            Got it
          </Button>
        </div>
      )}
      {showTip && (
        <div className="mt-2 flex flex-col gap-2 rounded-control border border-line bg-subtle/50 px-3 py-2.5 text-[13px] text-muted sm:flex-row sm:items-center sm:justify-between">
          <p>
            Tip: turn on <span className="font-medium text-text">Always Use HTTPS</span> for {h.domain} in Cloudflare, so visitors who type http:// are sent to https://.
          </p>
          <div className="flex shrink-0 items-center gap-2">
            <ButtonLink href={h.httpsSettingsUrl!} external size="sm" icon={<ArrowUpRight aria-hidden className="size-4" />}>
              Open in Cloudflare
            </ButtonLink>
            <Button size="sm" variant="ghost" onClick={dismissTip}>
              Got it
            </Button>
          </div>
        </div>
      )}
      <Dialog
        open={confirming && h.state === "conflict"}
        onClose={() => setConfirming(false)}
        title={`Replace the record for ${h.hostname}?`}
        footer={
          <>
            <Button onClick={() => setConfirming(false)}>Cancel</Button>
            <Button
              variant="danger"
              busy={act.busy === "make"}
              onClick={() => {
                setConfirming(false);
                make(h.confirm ?? undefined);
              }}
            >
              Replace
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3 text-[14.5px] text-muted">
          {h.existing && h.existing.length > 0 ? (
            <>
              <p>Cloudflare already has {h.existing.length === 1 ? "this record" : "these records"} for the name. Replacing sends its visitors to this site instead.</p>
              <ul className="flex flex-col gap-1.5">
                {h.existing.map((r, i) => (
                  <li key={i} className="rounded-control border border-line bg-subtle/60 px-3 py-2 font-mono text-[13px] text-text break-all">
                    {r.type ?? "?"} · {r.content ?? "?"}
                    {r.proxied !== null && <span className="text-muted"> · {r.proxied ? "proxied" : "DNS only"}</span>}
                  </li>
                ))}
              </ul>
            </>
          ) : (
            <p>A DNS record already exists for this name. Replacing sends its visitors to this site instead.</p>
          )}
        </div>
      </Dialog>
    </li>
  );
}
