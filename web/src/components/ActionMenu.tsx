import { useEffect, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { MoreHorizontal } from "lucide-react";
import { Button, cx } from "./ui";

export type ActionMenuItem =
  | { kind: "divider" }
  | {
      kind?: "item";
      label: string;
      icon?: ReactNode;
      tone?: "default" | "danger";
      href?: string;
      external?: boolean;
      disabled?: boolean;
      onClick?: () => void;
    };

/**
 * Portal-rendered 3-dots overflow menu: never clipped by card borders or
 * overflow-hidden containers, and automatically flips upward near the viewport bottom.
 */
export function ActionMenu({
  label,
  items,
  variant = "secondary",
}: {
  label: string;
  items: ActionMenuItem[];
  variant?: "secondary" | "ghost";
}) {
  const [open, setOpen] = useState(false);
  const [pos, setPos] = useState<{ top: number; left: number; flip: boolean } | null>(null);
  const btnRef = useRef<HTMLButtonElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!open) return;
    const place = () => {
      const r = btnRef.current?.getBoundingClientRect();
      if (!r) return;
      const menuWidth = 196;
      const spaceBelow = window.innerHeight - r.bottom;
      const flip = spaceBelow < 220 && r.top > spaceBelow;
      const left = Math.max(8, Math.min(r.right - menuWidth, window.innerWidth - menuWidth - 8));
      const top = flip ? r.top - 6 : r.bottom + 6;
      setPos({ top, left, flip });
    };
    place();
    const onDown = (e: MouseEvent) => {
      const t = e.target as Node;
      if (btnRef.current?.contains(t) || menuRef.current?.contains(t)) return;
      setOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    window.addEventListener("resize", place);
    window.addEventListener("scroll", place, true);
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("resize", place);
      window.removeEventListener("scroll", place, true);
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
    };
  }, [open]);

  if (items.length === 0) return null;

  return (
    <>
      <Button
        ref={btnRef}
        size="sm"
        variant={variant}
        aria-label={label}
        aria-expanded={open}
        icon={<MoreHorizontal aria-hidden className="size-4 text-muted" />}
        onClick={() => setOpen((v) => !v)}
      />
      {open &&
        pos &&
        createPortal(
          <div
            ref={menuRef}
            role="menu"
            style={{
              position: "fixed",
              left: pos.left,
              top: pos.top,
              transform: pos.flip ? "translateY(-100%)" : undefined,
              width: 196,
            }}
            className="z-50 rounded-control border border-line bg-surface p-1 shadow-pop ns-fade-in"
          >
            {items.map((item, idx) => {
              if (item.kind === "divider") {
                return <div key={`d-${idx}`} className="my-1 border-t border-line" />;
              }
              const cls = cx(
                "flex w-full items-center gap-2 rounded-[6px] px-2.5 py-1.5 text-left text-[13px] font-medium transition-colors disabled:opacity-50",
                item.tone === "danger" ? "text-bad hover:bg-bad-soft" : "text-text hover:bg-subtle",
              );
              if (item.href) {
                return (
                  <a
                    key={item.label}
                    role="menuitem"
                    href={item.href}
                    target={item.external ? "_blank" : undefined}
                    rel={item.external ? "noopener noreferrer" : undefined}
                    onClick={() => setOpen(false)}
                    className={cls}
                  >
                    {item.icon}
                    <span className="truncate">{item.label}</span>
                  </a>
                );
              }
              return (
                <button
                  key={item.label}
                  type="button"
                  role="menuitem"
                  disabled={item.disabled}
                  onClick={() => {
                    setOpen(false);
                    item.onClick?.();
                  }}
                  className={cls}
                >
                  {item.icon}
                  <span className="truncate">{item.label}</span>
                </button>
              );
            })}
          </div>,
          document.body,
        )}
    </>
  );
}
