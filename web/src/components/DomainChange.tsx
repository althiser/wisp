import { useState } from "react";
import { api, errorMessage } from "../api/client";
import { keys, storePublicHost } from "../api/queries";
import { invalidate } from "../api/store";
import type { Cloudflare } from "../api/types";
import { Button } from "./ui";
import { Dialog } from "./overlay";

/**
 * Saving a site's domains (SPEC section 16): names added under a connected
 * Cloudflare domain get a "Route <new> through Cloudflare" box, ticked when
 * the save also removes a name NextServer routed (a rename); removed routed
 * names are listed as no longer working on the internet.
 */
export interface DomainPlan {
  /** New names under a connected domain, with their box's default. */
  added: { hostname: string; route: boolean }[];
  /** Names NextServer routed that the save removes. */
  removed: string[];
}

const under = (h: string, zone: string) => h === zone || h.endsWith(`.${zone}`);

/** What a domain save changes at Cloudflare; null when nothing. */
export function planDomainChange(site: string, before: string[], after: string[], cf: Cloudflare | undefined): DomainPlan | null {
  if (!cf || !cf.tunnel || !cf.method) return null;
  const old = new Set(before.map((d) => d.toLowerCase()));
  const now = new Set(after.map((d) => d.toLowerCase()));
  const removed = cf.records.filter((r) => r.site === site && old.has(r.hostname) && !now.has(r.hostname)).map((r) => r.hostname);
  const zones = cf.domains.map((d) => d.name);
  const added = [...now]
    .filter((h) => !old.has(h) && zones.some((z) => under(h, z)))
    .map((hostname) => ({ hostname, route: true }));
  if (!added.length && !removed.length) return null;
  return { added, removed };
}

/** Routes the ticked names right after the save; returns the failures' messages. */
export async function routeNames(site: string, hostnames: string[]): Promise<string[]> {
  const failed: string[] = [];
  for (const h of hostnames) {
    try {
      storePublicHost(site, await api.makePublic(site, h));
    } catch (e) {
      failed.push(`${h}: ${errorMessage(e)}`);
    }
  }
  // Read again, so names that aren't routed say where they go right now.
  invalidate(keys.publicHosts(site));
  return failed;
}

export function DomainChangeDialog({
  plan,
  busy,
  onCancel,
  onSave,
}: {
  plan: DomainPlan | null;
  busy: boolean;
  onCancel: () => void;
  /** The names whose box is ticked. */
  onSave: (route: string[]) => void;
}) {
  const key = plan ? plan.added.map((a) => a.hostname).join(",") + "|" + plan.removed.join(",") : "";
  return <Inner key={key} plan={plan} busy={busy} onCancel={onCancel} onSave={onSave} />;
}

function Inner({ plan, busy, onCancel, onSave }: { plan: DomainPlan | null; busy: boolean; onCancel: () => void; onSave: (route: string[]) => void }) {
  const [ticked, setTicked] = useState<Record<string, boolean>>(() => Object.fromEntries((plan?.added ?? []).map((a) => [a.hostname, a.route])));
  return (
    <Dialog
      open={!!plan}
      onClose={onCancel}
      title="Save domains?"
      wide
      footer={
        <>
          <Button onClick={onCancel}>Cancel</Button>
          <Button variant="primary" busy={busy} onClick={() => plan && onSave(plan.added.filter((a) => ticked[a.hostname]).map((a) => a.hostname))}>
            Save
          </Button>
        </>
      }
    >
      {plan && (
      <div className="flex flex-col gap-3 text-[14.5px]">
        {plan.removed.map((h) => (
          <p key={h} className="text-bad">
            <span className="font-mono text-[13.5px] break-all">{h}</span> stops working on the internet.
          </p>
        ))}
        {plan.added.map((a) => (
          <label key={a.hostname} className="flex items-start gap-3">
            <input
              type="checkbox"
              className="mt-0.5 size-4 shrink-0 accent-accent"
              checked={!!ticked[a.hostname]}
              onChange={(e) => setTicked((t) => ({ ...t, [a.hostname]: e.target.checked }))}
            />
            <span>
              Route <span className="font-mono text-[13.5px] break-all">{a.hostname}</span> through Cloudflare
            </span>
          </label>
        ))}
      </div>
      )}
    </Dialog>
  );
}
