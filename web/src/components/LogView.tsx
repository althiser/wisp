import { Fragment, type ReactNode, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { ArrowDown, WrapText } from "lucide-react";
import { stream } from "../api/client";
import type { LogLine } from "../api/types";
import { formatClock } from "../lib/format";
import { cx } from "./ui";

const ROW = 20; // px, fixed so the list can be windowed
const OVERSCAN = 30;
export const MAX_LINES = 5000;

export type StreamStatus = "connecting" | "live" | "reconnecting" | "ended";

/**
 * Follows an SSE log stream. Incoming lines are buffered and applied at
 * most ~8 times a second, so a chatty app can't make the page stutter.
 * While paused, new lines are counted but not shown.
 */
export function useLogStream(path: string | null, paused = false) {
  const [lines, setLines] = useState<LogLine[]>([]);
  const [status, setStatus] = useState<StreamStatus>("connecting");
  const [held, setHeld] = useState(0);
  const [dropped, setDropped] = useState(0);
  const buf = useRef<LogLine[]>([]);
  const all = useRef<LogLine[]>([]);
  const pausedRef = useRef(paused);
  const timer = useRef<number | undefined>(undefined);

  const flush = useCallback(() => {
    timer.current = undefined;
    if (!buf.current.length) return;
    const next = all.current.concat(buf.current);
    buf.current = [];
    all.current = next.length > MAX_LINES ? next.slice(next.length - MAX_LINES) : next;
    if (!pausedRef.current) setLines(all.current);
  }, []);

  useEffect(() => {
    pausedRef.current = paused;
    if (!paused) {
      setLines(all.current);
      setHeld(0);
    }
  }, [paused]);

  useEffect(() => {
    if (!path) return;
    all.current = [];
    buf.current = [];
    setLines([]);
    setStatus("connecting");
    let first = true;
    const close = stream(path, {
      open: () => {
        // Every (re)connect starts by re-sending the tail.
        first = true;
        setStatus("live");
      },
      error: () => setStatus((s) => (s === "ended" ? s : "reconnecting")),
      lines: (d) => {
        const incoming = (d as { lines: LogLine[] }).lines;
        if (first) {
          // A (re)connect starts with the tail again: replace, don't append.
          first = false;
          all.current = [];
          buf.current = [];
        }
        buf.current.push(...incoming);
        if (pausedRef.current) setHeld((h) => h + incoming.length);
        if (timer.current === undefined) timer.current = window.setTimeout(flush, 120);
      },
      dropped: (d) => setDropped((n) => n + (d as { count: number }).count),
      end: () => {
        flush();
        setStatus("ended");
        close();
      },
    });
    return () => {
      window.clearTimeout(timer.current);
      timer.current = undefined;
      close();
    };
  }, [path, flush]);

  return { lines, status, held, dropped };
}

function Highlight({ text, q }: { text: string; q: string }) {
  if (!q) return <>{text}</>;
  const lower = text.toLowerCase();
  const needle = q.toLowerCase();
  const parts: ReactNode[] = [];
  let i = 0;
  let k = 0;
  for (;;) {
    const j = lower.indexOf(needle, i);
    if (j === -1) break;
    parts.push(<Fragment key={k++}>{text.slice(i, j)}</Fragment>);
    parts.push(
      <mark key={k++} className="rounded-sm bg-accent-soft text-accent-text outline outline-1 outline-accent/40">
        {text.slice(j, j + needle.length)}
      </mark>,
    );
    i = j + needle.length;
  }
  parts.push(<Fragment key={k++}>{text.slice(i)}</Fragment>);
  return <>{parts}</>;
}

const streamTone = { out: "text-text", err: "text-bad", system: "text-accent-text" } as const;

// Whether long log lines wrap. On by default; remembered per browser.
const WRAP_KEY = "ns.logWrap";
const wrapSubs = new Set<(v: boolean) => void>();
function readWrap(): boolean {
  try {
    return localStorage.getItem(WRAP_KEY) !== "0";
  } catch {
    return true;
  }
}

export function useLogWrap(): [boolean, (v: boolean) => void] {
  const [wrap, setWrapState] = useState(readWrap);
  useEffect(() => {
    wrapSubs.add(setWrapState);
    return () => {
      wrapSubs.delete(setWrapState);
    };
  }, []);
  const setWrap = useCallback((v: boolean) => {
    try {
      localStorage.setItem(WRAP_KEY, v ? "1" : "0");
    } catch {
      // private mode: keep it for this page only
    }
    wrapSubs.forEach((fn) => fn(v));
  }, []);
  return [wrap, setWrap];
}

/** A small toggle for wrapping long lines. */
export function WrapToggle({ className }: { className?: string }) {
  const [wrap, setWrap] = useLogWrap();
  return (
    <button
      type="button"
      aria-pressed={wrap}
      onClick={() => setWrap(!wrap)}
      className={cx(
        "inline-flex h-9 items-center gap-1.5 rounded-control border px-3 text-[13px] font-medium transition-colors",
        wrap ? "border-line-strong bg-subtle text-text" : "border-line text-muted hover:text-text",
        className,
      )}
    >
      <WrapText aria-hidden className="size-4" />
      <span className="max-sm:sr-only">Wrap lines</span>
    </button>
  );
}

/**
 * Windowed, monospace log list. Sticks to the bottom while the user is at
 * the bottom; scrolling up stops following until "Latest" is pressed.
 */
export function LogView({
  lines,
  highlight = "",
  empty,
  className,
  follow = true,
  label,
  showProcess = false,
  scrollToIndex = null,
  markIndex = null,
}: {
  lines: LogLine[];
  highlight?: string;
  empty: ReactNode;
  className?: string;
  follow?: boolean;
  label: string;
  /** Tag each background process's lines with its name (when all processes are shown together). */
  showProcess?: boolean;
  /** Scroll once to this line (near the top), e.g. a failed step's first error line. */
  scrollToIndex?: number | null;
  /** Tint this line. */
  markIndex?: number | null;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const [wrap] = useLogWrap();
  const [scrollTop, setScrollTop] = useState(0);
  const [height, setHeight] = useState(400);
  const [stuck, setStuck] = useState(true);

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setHeight(el.clientHeight));
    ro.observe(el);
    setHeight(el.clientHeight);
    return () => ro.disconnect();
  }, []);

  useLayoutEffect(() => {
    const el = ref.current;
    if (el && follow && stuck) {
      el.scrollTop = el.scrollHeight;
      setScrollTop(el.scrollTop);
    }
  }, [lines, follow, stuck, height, wrap]);

  // Scroll to scrollToIndex once its line is there (again when it changes).
  const scrolledTo = useRef<number | null>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el || scrollToIndex === null || scrollToIndex >= lines.length || scrolledTo.current === scrollToIndex) return;
    scrolledTo.current = scrollToIndex;
    const row = el.querySelector<HTMLElement>(`[data-row="${scrollToIndex}"]`);
    el.scrollTop = Math.max(0, (row && wrap ? row.offsetTop : scrollToIndex * ROW + 8) - ROW * 2);
    setScrollTop(el.scrollTop);
    setStuck(false);
  }, [scrollToIndex, lines, wrap]);

  const onScroll = () => {
    const el = ref.current!;
    setScrollTop(el.scrollTop);
    const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < ROW * 1.5;
    setStuck(atBottom);
  };

  // Unwrapped rows have a fixed height, so only the visible window is
  // rendered. Wrapped rows vary in height: all are rendered, and the
  // browser skips laying out the ones off screen (content-visibility).
  const first = wrap ? 0 : Math.max(0, Math.floor(scrollTop / ROW) - OVERSCAN);
  const last = wrap ? lines.length : Math.min(lines.length, Math.ceil((scrollTop + height) / ROW) + OVERSCAN);
  const visible = lines.slice(first, last);

  return (
    <div className={cx("relative", className)}>
      <div
        ref={ref}
        onScroll={onScroll}
        tabIndex={0}
        role="log"
        aria-label={label}
        aria-live="off"
        className="ns-scroll relative h-full overflow-auto rounded-card border border-line bg-surface font-mono text-[12.5px] leading-[20px]"
      >
        {lines.length === 0 ? (
          <div className="flex h-full items-center justify-center p-6 font-sans text-[14.5px] text-muted">{empty}</div>
        ) : (
          <div className={wrap ? undefined : "min-w-max"} style={{ paddingTop: first * ROW + 8, paddingBottom: (lines.length - last) * ROW + 8 }}>
            {visible.map((l, i) => (
              <div
                key={first + i}
                data-row={first + i}
                className={cx(
                  "flex gap-4 px-4",
                  first + i === markIndex ? "bg-bad-soft" : "hover:bg-subtle",
                  wrap ? "min-h-5 [contain-intrinsic-size:auto_20px] [content-visibility:auto]" : "h-5 whitespace-pre",
                )}
              >
                <span className="w-[4.5rem] shrink-0 select-none text-faint">{formatClock(l.time)}</span>
                <span className={cx(streamTone[l.stream] ?? streamTone.out, wrap && "min-w-0 whitespace-pre-wrap [overflow-wrap:anywhere]")}>
                  {showProcess && l.process && (
                    <span className="mr-2 inline-block rounded-[4px] bg-subtle px-1.5 align-[1px] font-sans text-[11px] font-medium leading-4 text-muted ring-1 ring-line">
                      {l.process}
                    </span>
                  )}
                  <Highlight text={l.text} q={highlight} />
                </span>
              </div>
            ))}
          </div>
        )}
      </div>
      {follow && !stuck && lines.length > 0 && (
        <button
          type="button"
          onClick={() => {
            const el = ref.current!;
            el.scrollTop = el.scrollHeight;
            setStuck(true);
          }}
          className="absolute bottom-4 left-1/2 inline-flex -translate-x-1/2 items-center gap-1.5 rounded-full border border-line-strong bg-surface px-3.5 py-1.5 text-[13px] font-medium text-text shadow-pop hover:bg-subtle ns-fade-in"
        >
          <ArrowDown aria-hidden className="size-3.5" />
          Latest
        </button>
      )}
    </div>
  );
}
