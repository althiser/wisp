import type { ReactNode } from "react";
import { Circle, CircleCheck, CircleMinus, CircleX, LoaderCircle } from "lucide-react";
import type { Deploy, DeployStep, StepStatus } from "../api/types";
import { formatDuration } from "../lib/format";
import { stepLabel } from "../lib/status";
import { cx } from "./ui";

function StepIcon({ status }: { status: StepStatus }) {
  const cls = "size-5 shrink-0";
  switch (status) {
    case "running":
      return <LoaderCircle aria-hidden className={cx(cls, "text-accent ns-spin")} />;
    case "succeeded":
      return <CircleCheck aria-hidden className={cx(cls, "text-ok ns-pop")} />;
    case "failed":
      return <CircleX aria-hidden className={cx(cls, "text-bad ns-pop")} />;
    case "cancelled":
      return <CircleMinus aria-hidden className={cx(cls, "text-faint")} />;
    case "skipped":
      return <CircleCheck aria-hidden className={cx(cls, "text-faint")} />;
    default:
      return <Circle aria-hidden className={cx(cls, "text-line-strong")} />;
  }
}

const statusWord: Record<StepStatus, string> = {
  pending: "not started",
  running: "in progress",
  succeeded: "done",
  failed: "failed",
  cancelled: "cancelled",
  skipped: "reused from an earlier deploy",
};

function stepTime(s: DeployStep, now: number): string | null {
  if (s.durationMs !== null) return formatDuration(s.durationMs);
  if (s.status === "running" && s.startedAt) return formatDuration(now - new Date(s.startedAt).getTime());
  return null;
}

/**
 * The deploy as a checklist. The one running step carries the motion.
 * `body` adds content under a step (the failed step's log).
 */
export function StepList({ deploy, now, body }: { deploy: Deploy; now: number; body?: (s: DeployStep) => ReactNode }) {
  return (
    <ol className="flex flex-col" aria-label="Deploy steps">
      {deploy.steps.map((s, i) => {
        const last = i === deploy.steps.length - 1;
        const time = stepTime(s, now);
        return (
          <li key={s.name} className="relative flex gap-3.5 pb-4 last:pb-0">
            {!last && (
              <span
                aria-hidden
                className={cx(
                  "absolute left-[9.5px] top-6 bottom-0.5 w-px transition-colors duration-500",
                  s.status === "succeeded" || s.status === "skipped" ? "bg-ok-dot" : "bg-line",
                )}
              />
            )}
            <StepIcon status={s.status} />
            <div className="min-w-0 flex-1">
              <div className="flex min-w-0 flex-1 items-baseline justify-between gap-4">
                <div className="min-w-0">
                  <p
                    className={cx(
                      "text-[14.5px]",
                      s.status === "pending" || s.status === "cancelled" || s.status === "skipped" ? "text-faint" : s.status === "failed" ? "font-semibold text-bad" : "text-text",
                      s.status === "running" && "font-semibold",
                    )}
                  >
                    {stepLabel(s.name, deploy.source.kind)}
                    <span className="sr-only">, {statusWord[s.status]}</span>
                  </p>
                  {s.detail && (s.status === "running" || s.status === "skipped") && <p className="mt-0.5 truncate text-[13px] text-muted ns-fade-in">{s.detail}</p>}
                </div>
                {time && <span className="shrink-0 text-[13px] tabular-nums text-faint">{time}</span>}
              </div>
              {body?.(s)}
            </div>
          </li>
        );
      })}
    </ol>
  );
}

export function deployFraction(d: Deploy): number {
  const n = d.steps.length || 1;
  const done = d.steps.filter((s) => s.status === "succeeded" || s.status === "skipped").length;
  const running = d.steps.some((s) => s.status === "running") ? 0.5 : 0;
  if (d.status === "succeeded") return 1;
  return Math.min(1, (done + running) / n);
}

export function ProgressBar({ deploy }: { deploy: Deploy }) {
  const f = deployFraction(deploy);
  const tone = deploy.status === "failed" ? "bg-bad" : deploy.status === "succeeded" ? "bg-ok-dot" : deploy.status === "cancelled" ? "bg-idle-dot" : "bg-accent";
  return (
    <div
      role="progressbar"
      aria-label="Deploy progress"
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(f * 100)}
      className="h-1.5 w-full overflow-hidden rounded-full bg-subtle"
    >
      <div className={cx("h-full rounded-full transition-[width] duration-700 ease-out", tone)} style={{ width: `${Math.max(f * 100, 3)}%` }} />
    </div>
  );
}
