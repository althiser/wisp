import { useEffect, useState } from "react";
import { Download, Pause, Play, Search, X } from "lucide-react";
import { api, errorMessage, logStreamPath } from "../../api/client";
import type { LogLine, Site } from "../../api/types";
import { Button, Input, Spinner, cx } from "../../components/ui";
import { LogView, MAX_LINES, WrapToggle, useLogStream } from "../../components/LogView";

export function Logs({ site }: { site: Site }) {
  const [paused, setPaused] = useState(false);
  const [query, setQuery] = useState("");
  const names = (site.config.backgroundProcesses ?? []).map((p) => p.name);
  // null = every line; "web" = the website's; else one background process.
  const [proc, setProc] = useState<string | null>(null);
  const filter = proc && (proc === "web" || names.includes(proc)) ? proc : null;
  const live = useLogStream(logStreamPath(site.name, 1000, filter), paused);
  const search = useSearch(site.name, query.trim(), filter);
  const searching = query.trim().length > 0;

  return (
    <div className="flex flex-col gap-3">
      {names.length > 0 && <ProcessFilter names={names} value={filter} onChange={setProc} />}
      <div className="flex items-center gap-2">
        <div className="relative min-w-0 flex-1">
          <Search aria-hidden className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-faint" />
          <Input
            type="search"
            aria-label="Search logs"
            placeholder="Search"
            className="pl-9 pr-9 [&::-webkit-search-cancel-button]:hidden"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Escape") setQuery("");
            }}
          />
          {query && (
            <button
              type="button"
              aria-label="Clear search"
              onClick={() => setQuery("")}
              className="absolute right-1 top-1/2 flex size-8 -translate-y-1/2 items-center justify-center rounded-control text-faint hover:text-text"
            >
              <X aria-hidden className="size-4" />
            </button>
          )}
        </div>
        {!searching && (
          <Button
            onClick={() => setPaused((p) => !p)}
            aria-pressed={paused}
            icon={paused ? <Play aria-hidden className="size-4" /> : <Pause aria-hidden className="size-4" />}
          >
            <span className="max-sm:sr-only">{paused ? "Resume" : "Pause"}</span>
          </Button>
        )}
        <WrapToggle />
        <Button onClick={() => api.downloadLogs(site.name)} icon={<Download aria-hidden className="size-4" />}>
          <span className="max-sm:sr-only">Download</span>
        </Button>
      </div>

      <StatusStrip
        searching={searching}
        search={search}
        paused={paused}
        held={live.held}
        status={live.status}
        count={live.lines.length}
        dropped={live.dropped}
      />

      <LogView
        label={searching ? "Search results" : "Live log"}
        className={names.length > 0 ? "h-[calc(100dvh-28rem)] min-h-[22rem]" : "h-[calc(100dvh-25rem)] min-h-[22rem]"}
        lines={searching ? (search.lines ?? []) : live.lines}
        highlight={searching ? query.trim() : ""}
        follow={!searching && !paused}
        showProcess={names.length > 0 && filter === null}
        empty={
          searching ? (
            search.busy ? <Spinner className="size-5 text-faint" /> : search.error ?? "No matching lines."
          ) : live.status === "connecting" ? (
            <Spinner className="size-5 text-faint" />
          ) : (
            "Nothing logged yet."
          )
        }
      />
    </div>
  );
}

function StatusStrip(p: {
  searching: boolean;
  search: ReturnType<typeof useSearch>;
  paused: boolean;
  held: number;
  status: string;
  count: number;
  dropped: number;
}) {
  let text: string;
  let tone: "live" | "muted" | "bad" = "muted";
  if (p.searching) {
    if (p.search.busy) text = "Searching…";
    else if (p.search.lines) text = `${p.search.lines.length}${p.search.truncated ? "+" : ""} matching ${p.search.lines.length === 1 ? "line" : "lines"}`;
    else text = "";
  } else if (p.status === "reconnecting") {
    text = "Reconnecting…";
    tone = "bad";
  } else if (p.paused) {
    text = p.held ? `Paused · ${p.held.toLocaleString()} new ${p.held === 1 ? "line" : "lines"}` : "Paused";
  } else if (p.status === "live") {
    text = "Live";
    tone = "live";
  } else {
    text = "Connecting…";
  }
  return (
    <div className="flex min-h-5 items-center justify-between gap-4 text-[13px]" role="status">
      <span className={cx("inline-flex items-center gap-2", tone === "bad" ? "text-bad" : "text-muted")}>
        {tone === "live" && <span aria-hidden className="size-2 rounded-full bg-ok-dot ns-pulse" />}
        {text}
      </span>
      {!p.searching && p.count >= MAX_LINES && <span className="text-faint">Showing the last {MAX_LINES.toLocaleString()} lines · download for more</span>}
      {!p.searching && p.dropped > 0 && p.count < MAX_LINES && <span className="text-faint">Some lines were skipped · download for all</span>}
    </div>
  );
}

/** All, the website, or one background process. */
function ProcessFilter({ names, value, onChange }: { names: string[]; value: string | null; onChange: (v: string | null) => void }) {
  const options: { value: string | null; label: string }[] = [
    { value: null, label: "All" },
    { value: "web", label: "Website" },
    ...names.map((n) => ({ value: n, label: n })),
  ];
  return (
    <div className="ns-scroll -mx-1 overflow-x-auto px-1 pb-0.5">
      <div role="radiogroup" aria-label="Show lines from" className="inline-flex rounded-control border border-line-strong bg-subtle p-0.5">
        {options.map((o, i) => (
          <button
            key={o.value ?? ""}
            type="button"
            role="radio"
            aria-checked={value === o.value}
            tabIndex={value === o.value ? 0 : -1}
            onClick={() => onChange(o.value)}
            onKeyDown={(e) => {
              const d = e.key === "ArrowRight" || e.key === "ArrowDown" ? 1 : e.key === "ArrowLeft" || e.key === "ArrowUp" ? -1 : 0;
              if (!d) return;
              e.preventDefault();
              const j = (i + d + options.length) % options.length;
              onChange(options[j]!.value);
              (e.currentTarget.parentElement?.querySelectorAll("button")[j] as HTMLButtonElement | undefined)?.focus();
            }}
            className={cx(
              "inline-flex h-8 items-center whitespace-nowrap rounded-[6px] px-3.5 text-sm font-medium transition-colors",
              value === o.value ? "bg-surface text-text shadow-card" : "text-muted hover:text-text",
            )}
          >
            {o.label}
          </button>
        ))}
      </div>
    </div>
  );
}

function useSearch(site: string, q: string, process: string | null) {
  const [state, setState] = useState<{ lines: LogLine[] | null; truncated: boolean; busy: boolean; error: string | null }>({
    lines: null,
    truncated: false,
    busy: false,
    error: null,
  });
  useEffect(() => {
    if (!q) {
      setState({ lines: null, truncated: false, busy: false, error: null });
      return;
    }
    let cancelled = false;
    setState((s) => ({ ...s, busy: true, error: null }));
    const t = window.setTimeout(() => {
      api.searchLogs(site, q, process).then(
        (r) => !cancelled && setState({ lines: r.lines, truncated: r.truncated, busy: false, error: null }),
        (e) => !cancelled && setState({ lines: null, truncated: false, busy: false, error: errorMessage(e) }),
      );
    }, 300);
    return () => {
      cancelled = true;
      window.clearTimeout(t);
    };
  }, [site, q, process]);
  return state;
}
