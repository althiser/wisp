import {
  forwardRef,
  useId,
  type ButtonHTMLAttributes,
  type InputHTMLAttributes,
  type ReactNode,
  type SelectHTMLAttributes,
  type TextareaHTMLAttributes,
} from "react";
import { Link } from "wouter";
import { LoaderCircle } from "lucide-react";
import type { Tone } from "../lib/status";

export const cx = (...c: (string | false | null | undefined)[]) => c.filter(Boolean).join(" ");

// ---- Buttons ------------------------------------------------------------

type Variant = "primary" | "secondary" | "ghost" | "danger";

const base =
  "inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-control font-medium select-none " +
  "transition-colors duration-150 disabled:cursor-not-allowed disabled:opacity-55 focus-visible:outline-offset-2";

const variants: Record<Variant, string> = {
  primary: "bg-accent text-on-accent hover:bg-accent-hover",
  secondary: "bg-surface text-text border border-line-strong hover:bg-subtle",
  ghost: "text-muted hover:text-text hover:bg-subtle",
  danger: "bg-bad text-on-bad hover:bg-bad-hover",
};

const sizes = {
  sm: "h-8 px-3 text-[13px]",
  md: "h-9 px-3.5 text-sm",
  lg: "h-11 px-5 text-[15px]",
};

const squareSizes = { sm: "size-8", md: "size-9", lg: "size-11" };

export interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: Variant;
  size?: keyof typeof sizes;
  busy?: boolean;
  icon?: ReactNode;
}

export const Button = forwardRef<HTMLButtonElement, ButtonProps>(function Button(
  { variant = "secondary", size = "md", busy, icon, className, children, disabled, type = "button", ...rest },
  ref,
) {
  return (
    <button
      ref={ref}
      type={type}
      className={cx(base, variants[variant], children ? sizes[size] : squareSizes[size], "[&>svg]:shrink-0", className)}
      disabled={disabled || busy}
      aria-busy={busy || undefined}
      {...rest}
    >
      {busy ? <LoaderCircle aria-hidden className="size-4 ns-spin" /> : icon}
      {children}
    </button>
  );
});

export function ButtonLink({
  href,
  variant = "secondary",
  size = "md",
  icon,
  children,
  className,
  external,
}: {
  href: string;
  variant?: Variant;
  size?: keyof typeof sizes;
  icon?: ReactNode;
  children: ReactNode;
  className?: string;
  external?: boolean;
}) {
  const cls = cx(base, variants[variant], sizes[size], className);
  if (external) {
    return (
      <a href={href} target="_blank" rel="noopener noreferrer" className={cls}>
        {icon}
        {children}
      </a>
    );
  }
  return (
    <Link href={href} className={cls}>
      {icon}
      {children}
    </Link>
  );
}

// ---- Form fields -------------------------------------------------------

const control =
  "w-full rounded-control border bg-surface text-text placeholder:text-faint transition-colors " +
  "focus:outline-none focus-visible:outline-2 focus-visible:outline-accent focus-visible:outline-solid focus-visible:border-accent " +
  "disabled:opacity-60";

export const Input = forwardRef<HTMLInputElement, InputHTMLAttributes<HTMLInputElement> & { invalid?: boolean; mono?: boolean }>(
  function Input({ invalid, mono, className, ...rest }, ref) {
    return (
      <input
        ref={ref}
        aria-invalid={invalid || undefined}
        className={cx(control, "h-10 px-3", mono ? "font-mono text-[13.5px]" : "text-[15px]", invalid ? "border-bad" : "border-line-strong", className)}
        {...rest}
      />
    );
  },
);

export const Select = forwardRef<
  HTMLSelectElement,
  SelectHTMLAttributes<HTMLSelectElement> & { invalid?: boolean; mono?: boolean }
>(function Select({ invalid, mono, className, ...rest }, ref) {
  return (
    <select
      ref={ref}
      aria-invalid={invalid || undefined}
      className={cx(control, "h-10 px-3", mono ? "font-mono text-[13.5px]" : "text-[15px]", invalid ? "border-bad" : "border-line-strong", className)}
      {...rest}
    />
  );
});

export const Textarea = forwardRef<
  HTMLTextAreaElement,
  TextareaHTMLAttributes<HTMLTextAreaElement> & { invalid?: boolean; mono?: boolean }
>(function Textarea({ invalid, mono, className, ...rest }, ref) {
  return (
    <textarea
      ref={ref}
      aria-invalid={invalid || undefined}
      className={cx(control, "px-3 py-2.5 leading-relaxed", mono ? "font-mono text-[13px]" : "text-[15px]", invalid ? "border-bad" : "border-line-strong", className)}
      {...rest}
    />
  );
});

/**
 * Label + control + one optional hint line + error. The render prop gets
 * the ids so the control can be wired to its label, hint and error.
 */
export function Field({
  label,
  hint,
  error,
  optional,
  children,
  className,
  id: fixedId,
}: {
  id?: string;
  label: ReactNode;
  hint?: ReactNode;
  error?: string | null;
  optional?: boolean;
  children: (props: { id: string; "aria-describedby"?: string; invalid: boolean }) => ReactNode;
  className?: string;
}) {
  const autoId = useId();
  const id = fixedId ?? autoId;
  const hintId = `${id}-hint`;
  const errId = `${id}-err`;
  const describedBy = [error ? errId : null, hint ? hintId : null].filter(Boolean).join(" ") || undefined;
  return (
    <div className={cx("flex flex-col gap-1.5", className)}>
      <label htmlFor={id} className="text-sm font-medium text-text">
        {label}
        {optional && <span className="font-normal text-faint"> (optional)</span>}
      </label>
      {children({ id, "aria-describedby": describedBy, invalid: !!error })}
      {error ? (
        <p id={errId} className="text-[13px] text-bad ns-fade-in" role="alert">
          {error}
        </p>
      ) : hint ? (
        <p id={hintId} className="text-[13px] text-muted">
          {hint}
        </p>
      ) : null}
    </div>
  );
}

// ---- Surfaces ----------------------------------------------------------

export function Card({ children, className, tone }: { children: ReactNode; className?: string; tone?: "bad" }) {
  return (
    <div
      className={cx(
        "rounded-card border bg-surface shadow-card",
        tone === "bad" ? "border-bad-line" : "border-line",
        className,
      )}
    >
      {children}
    </div>
  );
}

export function SectionTitle({ children, action }: { children: ReactNode; action?: ReactNode }) {
  return (
    <div className="mb-3 flex min-h-8 items-center justify-between gap-4">
      <h2 className="text-[15px] font-semibold text-text">{children}</h2>
      {action}
    </div>
  );
}

// ---- Status ------------------------------------------------------------

const dotTone: Record<Tone, string> = {
  ok: "bg-ok-dot",
  bad: "bg-bad",
  busy: "bg-accent ns-pulse",
  idle: "bg-idle-dot",
};

const textTone: Record<Tone, string> = {
  ok: "text-ok",
  bad: "text-bad",
  busy: "text-accent-text",
  idle: "text-muted",
};

export function StatusDot({ tone, className }: { tone: Tone; className?: string }) {
  return <span aria-hidden className={cx("inline-block size-2.5 shrink-0 rounded-full", dotTone[tone], className)} />;
}

export function StatusLabel({ tone, children, className }: { tone: Tone; children: ReactNode; className?: string }) {
  return (
    <span className={cx("inline-flex items-center gap-2 font-medium", textTone[tone], className)}>
      <StatusDot tone={tone} />
      {children}
    </span>
  );
}

export const toneText = textTone;

// ---- Feedback ----------------------------------------------------------

/** One sentence on what went wrong, one button to fix it. */
export function Problem({
  message,
  action,
  onAction,
  busy,
  secondary,
  className,
}: {
  message: ReactNode;
  action?: string;
  onAction?: () => void;
  busy?: boolean;
  secondary?: ReactNode;
  className?: string;
}) {
  return (
    <div
      role="alert"
      className={cx(
        "flex flex-col gap-3 rounded-card border border-bad-line bg-bad-soft px-4 py-3 sm:flex-row sm:items-center sm:justify-between ns-fade-in",
        className,
      )}
    >
      <p className="text-[14.5px] font-medium text-bad">{message}</p>
      {(action || secondary) && (
        <div className="flex shrink-0 items-center gap-2">
          {secondary}
          {action && onAction && (
            <Button size="sm" variant="secondary" onClick={onAction} busy={busy}>
              {action}
            </Button>
          )}
        </div>
      )}
    </div>
  );
}

/** A calm notice for "saved, not yet live" situations. */
export function Notice({ children, action }: { children: ReactNode; action?: ReactNode }) {
  return (
    <div className="flex flex-col gap-3 rounded-card border border-line bg-accent-soft px-4 py-3 sm:flex-row sm:items-center sm:justify-between ns-fade-in">
      <p className="text-[14.5px] text-text">{children}</p>
      {action && <div className="flex shrink-0 gap-2">{action}</div>}
    </div>
  );
}

export function Skeleton({ className }: { className?: string }) {
  return <div aria-hidden className={cx("rounded-md bg-subtle ns-skeleton", className)} />;
}

export function Spinner({ className }: { className?: string }) {
  return <LoaderCircle aria-hidden className={cx("size-4 ns-spin", className)} />;
}

/** Whole-area load failure: one sentence and a retry. */
export function LoadError({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <div className="flex flex-col items-center gap-4 py-20 text-center">
      <p className="text-[15px] text-text">{message}</p>
      <Button onClick={onRetry}>Try again</Button>
    </div>
  );
}

export function Kbd({ children }: { children: ReactNode }) {
  return <kbd className="rounded border border-line-strong bg-subtle px-1.5 py-0.5 font-mono text-[11.5px] text-muted">{children}</kbd>;
}
