import { Link } from "wouter";
import { ArrowLeft, ChevronRight } from "lucide-react";
import { useIIS } from "../api/queries";
import type { IISSite, IISStatus } from "../api/types";
import { Button, Card, Problem, SectionTitle, Skeleton, cx } from "../components/ui";
import { AddSiteChoice } from "./AddSite";

/** Add site → Import from IIS: the IIS sites on this server, with what NextServer would make of each. Nothing is typed. */
export function IISSites() {
  const iis = useIIS();
  const d = iis.data;

  return (
    <div className="mx-auto max-w-2xl">
      <Link href="/" className="mb-4 inline-flex items-center gap-1.5 rounded-control text-sm font-medium text-muted hover:text-text">
        <ArrowLeft aria-hidden className="size-4" />
        Sites
      </Link>
      <h1 className="mb-4 text-2xl font-semibold">Add a site</h1>
      <AddSiteChoice current="iis" />

      {!d ? (
        iis.error ? (
          <Problem message={iis.error.message} action="Check again" busy={iis.loading} onAction={() => void iis.reload()} />
        ) : (
          <Card className="overflow-hidden">
            {[0, 1, 2].map((i) => (
              <div key={i} className="flex items-center gap-4 border-t border-line px-5 py-5 first:border-t-0">
                <Skeleton className="h-4 w-32" />
                <Skeleton className="ml-auto h-4 w-24" />
              </div>
            ))}
          </Card>
        )
      ) : d.state !== "ok" ? (
        <NoIIS status={d} />
      ) : (
        <Sites status={d} checking={iis.loading} onCheck={() => void iis.reload()} />
      )}
    </div>
  );
}

const fallbackMessage: Record<string, string> = {
  not_installed: "IIS isn't installed on this server.",
  unavailable: "This NextServer can't import from IIS.",
};

/** No IIS on this server: says so and offers nothing else. */
function NoIIS({ status }: { status: IISStatus }) {
  return (
    <Card className="px-5 py-5 sm:px-6">
      <p className="text-[15px] font-medium">{status.message ?? fallbackMessage[status.state] ?? "NextServer can't read IIS's configuration."}</p>
    </Card>
  );
}

function Sites({ status, checking, onCheck }: { status: IISStatus; checking: boolean; onCheck: () => void }) {
  const sites = status.sites ?? [];
  const homes = status.pm2 ?? [];
  return (
    <div className="flex flex-col gap-8">
      <section>
        <SectionTitle
          action={
            <Button size="sm" variant="ghost" busy={checking} onClick={onCheck}>
              Check again
            </Button>
          }
        >
          Sites in IIS
        </SectionTitle>
        <Card className="overflow-hidden">
          {sites.length === 0 ? (
            <p className="px-5 py-5 text-[14.5px] text-muted">IIS has no sites.</p>
          ) : (
            <ul>
              {sites.map((s) => (
                <SiteRow key={s.plan.site} site={s} />
              ))}
            </ul>
          )}
        </Card>
      </section>

      {(homes.length > 0 || (status.problems ?? []).length > 0) && (
        <section className="flex flex-col gap-1 text-[12.5px] text-faint">
          {homes.map((h) => (
            <p key={h.path}>
              PM2 {h.user ? `of ${h.user}` : "for this server"}: {h.apps.length} {h.apps.length === 1 ? "app" : "apps"}
              {h.command ? ` · pm2 from ${h.command.how}` : h.problem ? ` · ${h.problem}` : ""}
            </p>
          ))}
          {(status.problems ?? []).map((p) => (
            <p key={p}>{p}</p>
          ))}
        </section>
      )}
    </div>
  );
}

const kindWords: Record<string, [string, string]> = {
  node: ["Node app run by PM2", "text-ok"],
  static: ["Static site", "text-ok"],
  unsupported: ["Can't be imported", "text-muted"],
};

function SiteRow({ site }: { site: IISSite }) {
  const p = site.plan;
  const [label, tone] = kindWords[p.kind] ?? [p.kind, "text-muted"];
  const line =
    p.kind === "unsupported"
      ? p.reason
      : p.kind === "node" && p.pm2
        ? `PM2 app ${p.pm2.name} on port ${p.upstream?.port ?? "?"}`
        : p.source?.path ?? p.physicalPath;
  const names = p.domains.length > 0 ? p.domains.join(", ") : p.anyName[0] ?? "";
  return (
    <li className="group relative flex items-center gap-4 border-t border-line px-5 py-4 first:border-t-0 transition-colors hover:bg-subtle">
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-baseline gap-x-2.5">
          <Link
            href={`/sites/new/iis/${encodeURIComponent(p.site)}`}
            className="truncate text-[15px] font-semibold text-text after:absolute after:inset-0 after:content-[''] focus-visible:outline-offset-4"
          >
            {p.site}
          </Link>
          {site.import ? (
            <span className="shrink-0 text-[13px] font-medium text-accent-text">Being imported</span>
          ) : (
            <span className={cx("shrink-0 text-[13px] font-medium", tone)}>{label}</span>
          )}
        </div>
        {line && <p className="mt-0.5 break-all text-[13.5px] text-muted">{line}</p>}
        {names && <p className="mt-0.5 truncate text-[12.5px] text-faint">{names}</p>}
      </div>
      <ChevronRight aria-hidden className="size-4 shrink-0 text-faint transition-transform group-hover:translate-x-0.5" />
    </li>
  );
}
