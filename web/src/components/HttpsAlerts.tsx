import { Link } from "wouter";
import { ChevronRight, ShieldAlert } from "lucide-react";
import { useHttps } from "../api/queries";

/**
 * Certificates that expire within 21 days with no replacement, have
 * expired, are missing or could not be obtained (SPEC section 17). On the
 * dashboard every site's; on a site page (site set) only its own. Each
 * links to the site's settings, where the certificate is chosen.
 */
export function HttpsAlerts({ site }: { site?: string }) {
  const h = useHttps();
  const alerts = (h.data?.alerts ?? []).filter((a) => !site || a.site === site);
  if (alerts.length === 0) return null;
  return (
    <ul className={site ? "flex flex-col gap-2" : "mb-4 flex flex-col gap-2"} aria-label="Certificate problems">
      {alerts.map((a) => (
        <li key={a.hostname} className="relative flex items-center gap-3 rounded-card border border-bad-line bg-bad-soft px-4 py-3">
          <ShieldAlert aria-hidden className="size-4 shrink-0 text-bad" />
          <p className="min-w-0 flex-1 text-[14px] text-bad">
            <Link href={`~/sites/${a.site}/settings`} className="font-semibold after:absolute after:inset-0 after:content-[''] hover:underline">
              {site ? a.hostname : `${a.site}: ${a.hostname}`}
            </Link>
            <span> · {a.message}</span>
          </p>
          <ChevronRight aria-hidden className="size-4 shrink-0 text-bad" />
        </li>
      ))}
    </ul>
  );
}
