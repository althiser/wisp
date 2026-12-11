import { Link } from "wouter";
import { ArrowLeft, ChevronRight } from "lucide-react";
import { useDocker, useImports } from "../api/queries";
import type { DockerContainer, DockerProject, DockerStatus, Import } from "../api/types";
import { Button, Card, Problem, SectionTitle, Skeleton, cx } from "../components/ui";
import { AddSiteChoice } from "./AddSite";

/** Add site → Import from Docker: Docker's state and its compose projects. Nothing is typed. */
export function DockerSites() {
  const docker = useDocker();
  const imports = useImports();
  const d = docker.data;

  return (
    <div className="mx-auto max-w-2xl">
      <Link href="/" className="mb-4 inline-flex items-center gap-1.5 rounded-control text-sm font-medium text-muted hover:text-text">
        <ArrowLeft aria-hidden className="size-4" />
        Sites
      </Link>
      <h1 className="mb-4 text-2xl font-semibold">Add a site</h1>
      <AddSiteChoice current="docker" />

      {!d ? (
        docker.error ? (
          <Problem message={docker.error.message} action="Check again" busy={docker.loading} onAction={() => void docker.reload()} />
        ) : (
          <Card className="overflow-hidden">
            {[0, 1].map((i) => (
              <div key={i} className="flex items-center gap-4 border-t border-line px-5 py-5 first:border-t-0">
                <Skeleton className="h-4 w-32" />
                <Skeleton className="ml-auto h-4 w-24" />
              </div>
            ))}
          </Card>
        )
      ) : d.state !== "running" ? (
        <NotRunning status={d} checking={docker.loading} onCheck={() => void docker.reload()} />
      ) : (
        <Running status={d} imports={imports.data ?? []} checking={docker.loading} onCheck={() => void docker.reload()} />
      )}
    </div>
  );
}

const fallbackMessage: Record<string, string> = {
  not_running: "Docker isn't running on this PC. Start Docker Desktop and try again.",
  not_answering: "Docker isn't answering yet. It may still be starting.",
  access_denied: "NextServer isn't allowed to use Docker on this PC.",
  too_old: "This version of Docker is too old for NextServer.",
  unavailable: "This NextServer can't import from Docker.",
};

function NotRunning({ status, checking, onCheck }: { status: DockerStatus; checking: boolean; onCheck: () => void }) {
  const message = status.message ?? fallbackMessage[status.state] ?? "NextServer can't reach Docker.";
  // The engine's own sentence usually says this already.
  const note = status.state !== "unavailable" && !/signed in/i.test(message);
  return (
    <Card className="flex flex-col gap-4 px-5 py-5 sm:px-6">
      <div className="flex flex-col gap-1">
        <p className="text-[15px] font-medium">{message}</p>
        {note && <p className="text-[13.5px] text-muted">Docker Desktop only runs while someone is signed in to Windows.</p>}
      </div>
      {status.state !== "unavailable" && (
        <Button className="self-start" busy={checking} onClick={onCheck}>
          Check again
        </Button>
      )}
    </Card>
  );
}

const verdictWords: Record<string, [string, string]> = {
  importable: ["Ready to import", "text-ok"],
  needs_repo: ["Needs its GitHub repo", "text-accent-text"],
  cannot_import: ["Can't be imported", "text-muted"],
};

function Running({ status, imports, checking, onCheck }: { status: DockerStatus; imports: Import[]; checking: boolean; onCheck: () => void }) {
  const projects = status.overview?.projects ?? [];
  const standalone = status.overview?.standalone ?? [];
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
          Sites in Docker
        </SectionTitle>
        <Card className="overflow-hidden">
          {projects.length === 0 ? (
            <p className="px-5 py-5 text-[14.5px] text-muted">No Docker Compose sites on this PC.</p>
          ) : (
            <ul>
              {projects.map((p) => (
                <ProjectRow key={p.project} project={p} imported={imports.find((i) => i.project === p.project) ?? null} />
              ))}
            </ul>
          )}
        </Card>
      </section>

      {standalone.length > 0 && (
        <section>
          <SectionTitle>Other containers</SectionTitle>
          <Card>
            <ul className="divide-y divide-line">
              {standalone.map((c) => (
                <ContainerRow key={c.id} c={c} />
              ))}
            </ul>
          </Card>
          <p className="mt-2 text-[13px] text-muted">Docker Compose didn't start these, so they can't be imported.</p>
        </section>
      )}

      {status.version && <p className="text-[12.5px] text-faint">Docker {status.version}</p>}
    </div>
  );
}

function ProjectRow({ project: p, imported }: { project: DockerProject; imported: Import | null }) {
  const [label, tone] = verdictWords[p.verdict] ?? [p.verdict, "text-muted"];
  const count = p.containers.length;
  const facts = [`${count} ${count === 1 ? "container" : "containers"}`, p.running < count ? `${p.running} running` : null].filter(Boolean).join(" · ");
  return (
    <li className="group relative flex items-center gap-4 border-t border-line px-5 py-4 first:border-t-0 transition-colors hover:bg-subtle">
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-baseline gap-x-2.5">
          <Link
            href={`/sites/new/docker/${encodeURIComponent(p.project)}`}
            className="truncate text-[15px] font-semibold text-text after:absolute after:inset-0 after:content-[''] focus-visible:outline-offset-4"
          >
            {p.project}
          </Link>
          {imported ? (
            <span className="shrink-0 text-[13px] font-medium text-accent-text">Imported as {imported.site}</span>
          ) : (
            <span className={cx("shrink-0 text-[13px] font-medium", tone)}>{label}</span>
          )}
        </div>
        <p className="mt-0.5 text-[13.5px] text-muted">{p.reason}</p>
        <p className="mt-0.5 text-[12.5px] text-faint">{facts}</p>
      </div>
      <ChevronRight aria-hidden className="size-4 shrink-0 text-faint transition-transform group-hover:translate-x-0.5" />
    </li>
  );
}

function ContainerRow({ c }: { c: DockerContainer }) {
  return (
    <li className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-0.5 px-5 py-3">
      <span className="min-w-0 truncate font-mono text-[13.5px]">{c.name}</span>
      <span className="min-w-0 truncate text-[13px] text-muted">
        {c.image} · {c.state === "running" ? "running" : c.status || c.state}
      </span>
    </li>
  );
}
