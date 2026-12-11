import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { ChevronRight } from "lucide-react";
import { Button, Field, Input, cx } from "./ui";

/**
 * Modal built on <dialog>: the browser handles the focus trap, Escape and
 * making the page behind it inert.
 */
export function Dialog({
  open,
  onClose,
  title,
  children,
  footer,
  wide,
}: {
  open: boolean;
  onClose: () => void;
  title: string;
  children: ReactNode;
  footer: ReactNode;
  /** A little wider, for dialogs with lists. */
  wide?: boolean;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();

  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) d.showModal();
    if (!open && d.open) d.close();
  }, [open]);

  return (
    <dialog
      ref={ref}
      aria-labelledby={titleId}
      onClose={onClose}
      onCancel={(e) => {
        e.preventDefault();
        onClose();
      }}
      onClick={(e) => {
        if (e.target === ref.current) onClose();
      }}
      className={cx(
        "m-auto w-[calc(100%-2rem)] rounded-card border border-line bg-surface p-0 text-text shadow-pop backdrop:bg-(--ns-backdrop)",
        wide ? "max-w-lg" : "max-w-md",
      )}
    >
      {open && (
        <div className="flex flex-col gap-5 p-6 ns-fade-in">
          <h2 id={titleId} className="text-lg font-semibold">
            {title}
          </h2>
          {children}
          <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">{footer}</div>
        </div>
      )}
    </dialog>
  );
}

/** Confirmation for irreversible actions: the user types the name. */
export function TypedConfirm({
  open,
  onClose,
  title,
  body,
  word,
  action,
  onConfirm,
  busy,
  error,
  wide,
  primary,
}: {
  open: boolean;
  onClose: () => void;
  title: string;
  body: ReactNode;
  word: string;
  action: string;
  onConfirm: () => void;
  busy?: boolean;
  error?: string | null;
  /** A little wider, for a body with lists. */
  wide?: boolean;
  /** The action button in the accent colour (a big step that can be undone) rather than red. */
  primary?: boolean;
}) {
  const [typed, setTyped] = useState("");
  useEffect(() => {
    if (open) setTyped("");
  }, [open]);
  const ok = typed.trim() === word;
  return (
    <Dialog
      open={open}
      onClose={onClose}
      title={title}
      wide={wide}
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button variant={primary ? "primary" : "danger"} disabled={!ok} busy={busy} form="typed-confirm" type="submit">
            {action}
          </Button>
        </>
      }
    >
      <form
        id="typed-confirm"
        className="flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          if (ok) onConfirm();
        }}
      >
        <div className="text-[14.5px] text-muted">{body}</div>
        <Field
          label={
            <>
              Type <span className="font-mono font-semibold text-text">{word}</span> to confirm
            </>
          }
          error={error}
        >
          {(p) => (
            <Input
              {...p}
              mono
              autoFocus
              autoComplete="off"
              spellCheck={false}
              value={typed}
              onChange={(e) => setTyped(e.target.value)}
            />
          )}
        </Field>
      </form>
    </Dialog>
  );
}

export function Disclosure({
  label,
  summary,
  children,
  defaultOpen = false,
  forceOpen,
  lazy,
}: {
  /** Don't render the content until first opened. */
  lazy?: boolean;
  label: string;
  summary?: ReactNode;
  children: ReactNode;
  defaultOpen?: boolean;
  /** Opens it (e.g. when a field inside has an error). */
  forceOpen?: boolean;
}) {
  const [open, setOpen] = useState(defaultOpen);
  const [opened, setOpened] = useState(defaultOpen);
  const id = useId();
  useEffect(() => {
    if (open) setOpened(true);
  }, [open]);
  useEffect(() => {
    if (forceOpen) setOpen(true);
  }, [forceOpen]);
  return (
    <div>
      <button
        type="button"
        aria-expanded={open}
        aria-controls={id}
        onClick={() => setOpen((o) => !o)}
        className="group -mx-2 flex w-[calc(100%+1rem)] items-center gap-2 rounded-control px-2 py-1.5 text-left text-sm font-medium text-muted hover:text-text"
      >
        <ChevronRight aria-hidden className={cx("size-4 transition-transform duration-150", open && "rotate-90")} />
        <span>{label}</span>
        {summary && !open && <span className="min-w-0 truncate font-normal text-faint">{summary}</span>}
      </button>
      <div id={id} hidden={!open} className="pt-3">
        {(!lazy || opened) && children}
      </div>
    </div>
  );
}
