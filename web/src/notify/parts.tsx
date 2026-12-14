// Pieces shared by the bell and the notifications screen: the severity glyph,
// the springy unread badge, one notification row and its context menu.
import type { QueryClient } from "@tanstack/react-query";
import { BellOff, Check, CircleAlert, CircleDot, Info, Link2, OctagonAlert, SquareArrowOutUpRight, Trash2, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, useSyncExternalStore, type KeyboardEvent, type MouseEvent, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { isExternal, unreadLabel } from "./logic";
import { openItem } from "./live";
import { markRead, muteEvent, removeNotifications } from "./queries";
import type { InboxItem, Severity } from "./types";

// ---------------------------------------------------------------- bell open state (Shift+N)

let bellOpen = false;
const subs = new Set<() => void>();
export function setBellOpen(v: boolean) {
  if (bellOpen === v) return;
  bellOpen = v;
  subs.forEach((f) => f());
}
export const toggleBell = () => setBellOpen(!bellOpen);
export const useBellOpen = () =>
  useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => bellOpen,
  );

/** The clock relative times are measured against; ticks every 30s ("3m ago" is minute-grained). */
export function useNow(): number {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 30_000);
    return () => clearInterval(t);
  }, []);
  return now;
}

/** Arrow keys / j k move focus between the rows ([role=option]) of a list; Home and End jump. Returns whether it handled the key. */
export function moveFocus(list: HTMLElement | null, key: string): boolean {
  const rows = [...(list?.querySelectorAll<HTMLElement>("[role=option]") ?? [])];
  if (!rows.length) return false;
  const i = rows.indexOf(document.activeElement as HTMLElement);
  const next =
    key === "ArrowDown" || key === "j" ? Math.min(rows.length - 1, i + 1) : key === "ArrowUp" || key === "k" ? Math.max(0, i < 0 ? 0 : i - 1) : key === "Home" ? 0 : key === "End" ? rows.length - 1 : -2;
  if (next === -2) return false;
  rows[next]!.focus();
  rows[next]!.scrollIntoView({ block: "nearest" });
  return true;
}

// ---------------------------------------------------------------- severity

export const SEVERITY_LABEL: Record<Severity, string> = { info: "Info", warning: "Warning", critical: "Critical" };
const sevIcon = { info: Info, warning: TriangleAlert, critical: OctagonAlert } as const;
export const sevText: Record<Severity, string> = { info: "text-accent", warning: "text-warning", critical: "text-danger" };
const sevTint: Record<Severity, string> = { info: "bg-accent/12", warning: "bg-warning/12", critical: "bg-danger/14" };

/** Severity as glyph + colour (never colour alone, WCAG 1.4.1), in a fixed 24px tile. */
export function SeverityGlyph({ severity, dim, className }: { severity: Severity; dim?: boolean; className?: string }) {
  const Icon = sevIcon[severity] ?? CircleAlert;
  return (
    <span
      aria-label={SEVERITY_LABEL[severity]}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an icon tile, not an image file
      role="img"
      className={cn("grid size-6 shrink-0 place-items-center rounded-xs transition-opacity duration-[calc(160ms*var(--k-dur,1))]", sevTint[severity], sevText[severity], dim && "opacity-55", className)}
    >
      <Icon size={13} strokeWidth={2.1} aria-hidden />
    </span>
  );
}

// ---------------------------------------------------------------- badge

/**
 * The unread count over the bell: absolutely placed (the bell never moves), tabular
 * digits, the number rolls up or down with a spring and the pill pops on arrival.
 */
export function UnreadBadge({ count, className }: { count: number; className?: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  // The direction of the last change, kept from the previous render (React's "storing information from previous renders").
  const [seen, setSeen] = useState({ count, up: true });
  if (seen.count !== count) setSeen({ count, up: count > seen.count });
  const up = seen.count !== count ? count > seen.count : seen.up;
  const label = unreadLabel(count);
  return (
    <AnimatePresence initial={false}>
      {count > 0 && (
        <motion.span
          key="badge"
          aria-hidden
          initial={{ scale: reduce ? 1 : 0.4, opacity: 0 }}
          animate={{ scale: 1, opacity: 1 }}
          exit={{ scale: reduce ? 1 : 0.4, opacity: 0 }}
          transition={spring}
          className={cn(
            "pointer-events-none absolute -top-0.5 -right-0.5 flex h-4 min-w-4 items-center justify-center overflow-hidden rounded-full bg-danger px-1 text-[10px] leading-none font-semibold text-on-accent tabular-nums shadow-[0_0_0_2px_var(--color-bg)]",
            className,
          )}
        >
          <AnimatePresence initial={false} mode="popLayout">
            <motion.span
              key={label}
              initial={reduce ? { opacity: 0 } : { y: up ? 8 : -8, opacity: 0, filter: "blur(1px)" }}
              animate={{ y: 0, opacity: 1, filter: "blur(0px)" }}
              exit={reduce ? { opacity: 0 } : { y: up ? -8 : 8, opacity: 0, filter: "blur(1px)" }}
              transition={spring}
            >
              {label}
            </motion.span>
          </AnimatePresence>
        </motion.span>
      )}
    </AnimatePresence>
  );
}

// ---------------------------------------------------------------- row

/** The menu for one notification; every entry is also a hover action or a key on the screen. */
export function itemMenu(qc: QueryClient, item: InboxItem, push: (p: string) => void, extra: MenuEntry[] = []): MenuEntry[] {
  const href = item.link ? (isExternal(item.link) ? item.link : `${location.origin}${item.link}`) : "";
  return [
    { kind: "item", label: item.link && isExternal(item.link) ? "Open in new tab" : "Open", icon: SquareArrowOutUpRight, shortcut: ["o"], disabled: item.link ? false : "This notification has no link", onSelect: () => openItem(qc, item, push) },
    item.read
      ? { kind: "item", label: "Mark unread", icon: CircleDot, shortcut: ["e"], onSelect: () => void markRead(qc, [item.id], false) }
      : { kind: "item", label: "Mark read", icon: Check, shortcut: ["e"], onSelect: () => void markRead(qc, [item.id], true) },
    { kind: "item", label: "Copy link", icon: Link2, disabled: href ? false : "This notification has no link", onSelect: () => void copy(href, "link") },
    ...extra,
    { kind: "separator" },
    { kind: "item", label: `Mute ${item.event}…`, icon: BellOff, onSelect: () => void muteEvent(qc, item.event) },
    { kind: "item", label: "Delete", icon: Trash2, danger: true, shortcut: ["delete"], onSelect: () => void removeNotifications(qc, [item.id]) },
  ];
}

/**
 * One notification. Unread: a blue dot in the gutter and a brighter, heavier title
 * (Mail's convention). The time and the hover actions share one slot, so showing
 * the actions moves nothing.
 */
export function NotificationRow({
  item,
  active,
  selected,
  actions,
  onOpen,
  onContextMenu,
  onKeyDown,
  onPointerDown,
  rowRef,
  now,
}: {
  item: InboxItem;
  active?: boolean;
  selected?: boolean;
  actions?: ReactNode;
  onOpen: (e: MouseEvent | KeyboardEvent) => void;
  onContextMenu?: (e: MouseEvent) => void;
  onKeyDown?: (e: KeyboardEvent) => void;
  onPointerDown?: (e: MouseEvent) => void;
  rowRef?: (el: HTMLDivElement | null) => void;
  now: number;
}) {
  return (
    <div
      ref={rowRef}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a rich row in an ARIA listbox
      role="option"
      aria-selected={selected ?? active ?? false}
      tabIndex={active === false ? -1 : 0}
      data-id={item.id}
      onClick={onOpen}
      onMouseDown={onPointerDown}
      onKeyDown={(e) => {
        onKeyDown?.(e);
        if (!e.defaultPrevented && e.key === "Enter") onOpen(e);
      }}
      onContextMenu={onContextMenu}
      className={cn(
        "group/row relative flex cursor-default gap-2.5 rounded-sm py-2 pr-2 pl-4 outline-none select-none",
        "transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.995]",
        selected ? "bg-accent/14" : active ? "bg-tint/[0.06]" : "hover:bg-tint/[0.04]",
        "focus-visible:bg-tint/[0.06] focus-visible:shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_60%,transparent)]",
      )}
    >
      <span
        aria-label={item.read ? undefined : "Unread"}
        className={cn(
          "absolute top-[17px] left-1.5 size-1.5 rounded-full bg-accent transition-[opacity,scale] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.56,0.64,1)]",
          item.read ? "scale-50 opacity-0" : "scale-100 opacity-100",
        )}
      />
      <SeverityGlyph severity={item.severity} dim={item.read} className="mt-px" />
      <div className="min-w-0 flex-1">
        <div className="flex h-5 items-center gap-2">
          <span className={cn("min-w-0 flex-1 truncate text-[13px] transition-colors", item.read ? "text-fg-muted" : "font-medium text-fg")}>{item.title}</span>
          <span className="relative h-5 shrink-0">
            <time
              dateTime={item.createdAt}
              title={new Date(item.createdAt).toLocaleString()}
              className={cn(
                "block font-mono text-2xs leading-5 text-fg-subtle tabular-nums transition-opacity duration-[calc(120ms*var(--k-dur,1))]",
                actions && "group-hover/row:opacity-0 group-focus-within/row:opacity-0",
                actions && active && "opacity-0",
              )}
            >
              {ago(item.createdAt, now)}
            </time>
            {actions && (
              <span
                className={cn(
                  "absolute top-1/2 -right-1 flex -translate-y-1/2 items-center gap-0.5 rounded-sm bg-surface-2 p-0.5 opacity-0 shadow-pop transition-opacity duration-[calc(120ms*var(--k-dur,1))] group-hover/row:opacity-100 group-focus-within/row:opacity-100",
                  active && "opacity-100",
                )}
              >
                {actions}
              </span>
            )}
          </span>
        </div>
        {item.body && <p className={cn("line-clamp-2 text-xs leading-4 text-pretty", item.read ? "text-fg-subtle" : "text-fg-muted")}>{item.body}</p>}
      </div>
    </div>
  );
}
