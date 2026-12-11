import { useEffect, useRef } from "react";
import { ChevronRight, Globe, Plus, RotateCw } from "lucide-react";
import { Link } from "wouter";
import { api } from "../api/client";
import { keys } from "../api/queries";
import { invalidate, useQuery } from "../api/store";
import type { Cloudflare, CloudflareRoutes } from "../api/types";
import { Button, Skeleton, cx } from "./ui";
import { useAction } from "../lib/useAction";

type RouteItem = CloudflareRoutes["names"][number];
type ElsewhereItem = CloudflareRoutes["elsewhere"][number];

const routesKey = "cloudflare-routes";

/** Split "dev.sellthebrainrot.com" under "sellthebrainrot.com" into prefix + suffix. */
function splitHost(hostname: string, domain: string): { prefix: string; suffix: string } {
  const h = hostname.toLowerCase();
  const d = domain.toLowerCase();
  if (h === d) return { prefix: hostname, suffix: "" };
  if (h.endsWith("." + d)) {
    return { prefix: hostname.slice(0, hostname.length - d.length - 1), suffix: "." + domain };
  }
  return { prefix: hostname, suffix: "" };
}

/** Find which connected domain owns hostname (longest suffix match). */
function ownerDomain(hostname: string, domains: string[]): string | null {
  const h = hostname.toLowerCase();
  let best: string | null = null;
  for (const d of domains) {
    const dl = d.toLowerCase();
    if (h === dl || h.endsWith("." + dl)) {
      if (!best || dl.length > best.length) best = d;
    }
  }
  return best;
}

/**
 * Settings → Internet → Cloudflare Tunnel: domains grouped with their active
 * tunnel routes and collapsible external routes.
 */
export function TunnelRoutes({
  c,
  onAddDomain,
  addingDomain,
}: {
  c: Cloudflare;
  onAddDomain?: () => void;
  addingDomain?: boolean;
}) {
  const q = useQuery<CloudflareRoutes>(routesKey, api.cloudflareRoutes);
  const act = useAction();

  // NextServer's records changed (routed or removed somewhere): read again.
  const recordKey = c.records.map((r) => r.hostname).join(",");
  const lastKey = useRef(recordKey);
  useEffect(() => {
    if (lastKey.current === recordKey) return;
    lastKey.current = recordKey;
    invalidate(routesKey);
  }, [recordKey]);

  const routeAgain = (site: string, hostname: string) =>
    void act.run(hostname, async () => {
      await api.makePublic(site, hostname);
      invalidate(keys.publicHosts(site));
      await q.reload();
    });

  const r = q.data;
  const domainNames = c.domains.map((d) => d.name);

  // Build per-domain buckets.
  type Bucket = {
    domain: string;
    names: RouteItem[];
    elsewhere: ElsewhereItem[];
    unreadable: string[];
  };
  const buckets = new Map<string, Bucket>();
  for (const d of domainNames) {
    buckets.set(d.toLowerCase(), { domain: d, names: [], elsewhere: [], unreadable: [] });
  }
  const extraNames: RouteItem[] = [];
  const extraElsewhere: ElsewhereItem[] = [];

  if (r) {
    for (const u of r.unreadable) {
      const b = buckets.get(u.domain.toLowerCase());
      if (b) b.unreadable.push(u.message);
      else buckets.set(u.domain.toLowerCase(), { domain: u.domain, names: [], elsewhere: [], unreadable: [u.message] });
    }
    for (const n of r.names) {
      const owner = ownerDomain(n.hostname, domainNames);
      if (owner) buckets.get(owner.toLowerCase())!.names.push(n);
      else extraNames.push(n);
    }
    for (const o of r.elsewhere) {
      const owner = ownerDomain(o.hostname, domainNames);
      if (owner) buckets.get(owner.toLowerCase())!.elsewhere.push(o);
      else extraElsewhere.push(o);
    }
  }

  // Sort domains so ones with active routes on this server appear first.
  const orderedBuckets = [...buckets.values()].sort((a, b) => {
    const aHas = a.names.length > 0 ? 1 : 0;
    const bHas = b.names.length > 0 ? 1 : 0;
    if (aHas !== bHas) return bHas - aHas;
    return a.domain.localeCompare(b.domain);
  });

  return (
    <section aria-labelledby="tunnel-domains" className="px-5 py-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <h3 id="tunnel-domains" className="text-[12px] font-semibold tracking-wider text-muted uppercase">
          Domains
        </h3>
        <div className="flex items-center gap-1.5">
          <Button size="sm" variant="ghost" icon={<RotateCw aria-hidden className="size-3.5" />} busy={q.loading && !!r} onClick={() => void q.reload()}>
            Check again
          </Button>
          {onAddDomain && (
            <Button size="sm" variant="secondary" icon={<Plus aria-hidden className="size-3.5" />} busy={addingDomain} onClick={onAddDomain}>
              Add domain
            </Button>
          )}
        </div>
      </div>

      {!r && q.error && <p className="text-[13.5px] text-bad">{q.error.message}</p>}
      {!r && !q.error && <Skeleton className="h-16" />}

      {r && orderedBuckets.length === 0 && extraNames.length === 0 && (
        <p className="text-[13.5px] text-muted">No domains connected yet.</p>
      )}

      {r && (orderedBuckets.length > 0 || extraNames.length > 0) && (
        <div className="divide-y divide-line">
          {orderedBuckets.map((b) => {
            const missingCount = b.names.filter((n) => n.missing).length;
            const summary =
              missingCount > 0
                ? `${missingCount} ${missingCount === 1 ? "route needs" : "routes need"} attention`
                : b.names.length > 0
                  ? `${b.names.length} active ${b.names.length === 1 ? "route" : "routes"}`
                  : "No routes on this server";

            return (
              <div key={b.domain} className="py-3.5 first:pt-1 last:pb-1">
                {/* Parent domain row */}
                <div className="flex items-center justify-between gap-3">
                  <div className="flex min-w-0 items-center gap-2">
                    <Globe aria-hidden className="size-4 shrink-0 text-muted" />
                    <span className="truncate font-mono text-[14px] font-semibold text-text">{b.domain}</span>
                  </div>
                  <span className={cx("shrink-0 text-[12.5px]", missingCount > 0 ? "font-medium text-bad" : "text-muted")}>
                    {summary}
                  </span>
                </div>

                {/* Indented child routes */}
                {(b.unreadable.length > 0 || b.names.length > 0 || b.elsewhere.length > 0) && (
                  <div className="mt-2 space-y-1 pl-6">
                    {b.unreadable.map((msg) => (
                      <p key={msg} className="text-[12.5px] text-muted">
                        {msg}
                      </p>
                    ))}

                    {b.names.map((n) => {
                      const parts = splitHost(n.hostname, b.domain);
                      if (n.missing) {
                        return (
                          <div
                            key={n.hostname}
                            className="-mx-2.5 flex flex-col gap-2 rounded-control bg-bad-soft px-2.5 py-2 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
                          >
                            <div className="min-w-0">
                              <div className="flex items-center gap-2">
                                <span aria-hidden className="size-[7px] shrink-0 rounded-full bg-bad" />
                                <span className="truncate font-mono text-[13px]">
                                  <span className="font-semibold text-text">{parts.prefix}</span>
                                  {parts.suffix && <span className="text-muted">{parts.suffix}</span>}
                                </span>
                              </div>
                              <p className="mt-0.5 pl-4 text-[12.5px] text-bad">
                                Missing at Cloudflare
                                {n.site && (
                                  <>
                                    {" · site "}
                                    <Link href={`~/sites/${encodeURIComponent(n.site)}/settings`} className="underline">
                                      {n.site}
                                    </Link>
                                  </>
                                )}
                              </p>
                            </div>
                            {n.site && (
                              <Button
                                size="sm"
                                className="self-start sm:self-center"
                                busy={act.busy === n.hostname}
                                onClick={() => routeAgain(n.site!, n.hostname)}
                              >
                                Route again
                              </Button>
                            )}
                          </div>
                        );
                      }
                      return (
                        <div
                          key={n.hostname}
                          className="-mx-2.5 flex flex-col gap-0.5 rounded-control px-2.5 py-1.5 transition-colors hover:bg-subtle/60 sm:flex-row sm:items-center sm:justify-between sm:gap-4"
                        >
                          <div className="flex min-w-0 items-center gap-2">
                            <span aria-hidden className="size-[7px] shrink-0 rounded-full bg-ok-dot" />
                            <span className="truncate font-mono text-[13px]">
                              <span className="font-semibold text-text">{parts.prefix}</span>
                              {parts.suffix && <span className="text-muted">{parts.suffix}</span>}
                            </span>
                          </div>
                          <div className="flex shrink-0 items-center gap-1.5 pl-4 text-[12.5px] sm:pl-0">
                            {n.site ? (
                              <>
                                <span className="text-faint">→</span>
                                <Link href={`~/sites/${encodeURIComponent(n.site)}/settings`} className="font-medium text-accent-text hover:underline">
                                  {n.site}
                                </Link>
                              </>
                            ) : (
                              <span className="text-muted">No site has this name (404)</span>
                            )}
                          </div>
                        </div>
                      );
                    })}

                    {b.elsewhere.length > 0 && (
                      <details className="group pt-0.5">
                        <summary className="flex cursor-pointer list-none items-center gap-1.5 py-1 text-[12.5px] text-muted select-none hover:text-text [&::-webkit-details-marker]:hidden">
                          <ChevronRight aria-hidden className="size-3.5 transition-transform duration-150 group-open:rotate-90" />
                          <span>
                            {b.elsewhere.length} {b.elsewhere.length === 1 ? "route" : "routes"} going elsewhere
                          </span>
                        </summary>
                        <div className="mt-1 space-y-1.5 pb-1 pl-5">
                          {b.elsewhere.map((o) => {
                            const parts = splitHost(o.hostname, b.domain);
                            return (
                              <div key={o.hostname} className="flex flex-col gap-0.5 text-[12.5px] sm:flex-row sm:items-center sm:justify-between sm:gap-4">
                                <span className="truncate font-mono">
                                  <span className="text-text">{parts.prefix}</span>
                                  {parts.suffix && <span className="text-muted">{parts.suffix}</span>}
                                </span>
                                <span className="truncate text-muted">
                                  {o.tunnel ? (
                                    <>
                                      {o.tunnel.name ? o.tunnel.name : "Another Cloudflare tunnel"}
                                      {o.tunnel.service ? <span className="text-faint"> · {o.tunnel.service.replace(/^https?:\/\//, "")}</span> : null}
                                    </>
                                  ) : (
                                    <span className="font-mono">
                                      {o.type} {o.content}
                                    </span>
                                  )}
                                </span>
                              </div>
                            );
                          })}
                        </div>
                      </details>
                    )}
                  </div>
                )}
              </div>
            );
          })}

          {extraNames.length > 0 && (
            <div className="py-3.5 first:pt-1 last:pb-1">
              <div className="space-y-1">
                {extraNames.map((n) => (
                  <div key={n.hostname} className="flex flex-col gap-0.5 py-1 text-[13px] sm:flex-row sm:items-center sm:justify-between">
                    <span className="font-mono text-text">{n.hostname}</span>
                    {n.site && (
                      <Link href={`~/sites/${encodeURIComponent(n.site)}/settings`} className="font-medium text-accent-text hover:underline">
                        {n.site}
                      </Link>
                    )}
                  </div>
                ))}
              </div>
            </div>
          )}

          {extraElsewhere.length > 0 && (
            <div className="py-3.5 first:pt-1 last:pb-1">
              <details className="group">
                <summary className="flex cursor-pointer list-none items-center gap-1.5 text-[12.5px] text-muted select-none hover:text-text [&::-webkit-details-marker]:hidden">
                  <ChevronRight aria-hidden className="size-3.5 transition-transform duration-150 group-open:rotate-90" />
                  <span>
                    {extraElsewhere.length} other {extraElsewhere.length === 1 ? "route" : "routes"} going elsewhere
                  </span>
                </summary>
                <div className="mt-1.5 space-y-1.5 pl-5 text-[12.5px]">
                  {extraElsewhere.map((o) => (
                    <div key={o.hostname} className="flex flex-col gap-0.5 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
                      <span className="truncate font-mono text-text">{o.hostname}</span>
                      <span className="truncate text-muted">{o.tunnel?.name ?? `${o.type} ${o.content}`}</span>
                    </div>
                  ))}
                </div>
              </details>
            </div>
          )}
        </div>
      )}

      {act.error && (
        <p role="alert" className="mt-3 text-[13px] text-bad">
          {act.error.message}
        </p>
      )}
    </section>
  );
}
