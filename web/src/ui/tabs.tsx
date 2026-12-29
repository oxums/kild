// Tabs with a spring indicator. IconTabs: icon-only (labels in tooltips) with
// a sliding pill — the service panel. Tabs: text tabs with a sliding underline.
import type { LucideIcon } from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useId, useRef } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { rovingKeys } from "./roving";
import { Tip } from "./tooltip";
import "./ui.css";

export interface TabItem<T extends string> {
  value: T;
  label: string;
  icon?: LucideIcon;
  disabled?: string;
  /** Keyboard shortcut shown in the tab's tooltip. */
  shortcut?: string[];
}

interface Props<T extends string> {
  value: T;
  onChange: (v: T) => void;
  className?: string;
  "aria-label"?: string;
}

export function IconTabs<T extends string>({
  value,
  onChange,
  items,
  className,
  "aria-label": ariaLabel,
}: Props<T> & { items: (TabItem<T> & { icon: LucideIcon })[] }) {
  const id = useId();
  const spring = useSpring("snappy");
  return (
    <div
      role="tablist"
      tabIndex={-1}
      aria-label={ariaLabel}
      onKeyDown={(e) => rovingKeys(e, items, value, onChange)}
      className={cn("inline-flex items-center gap-0.5", className)}
    >
      {items.map((it) => {
        const active = it.value === value;
        const Icon = it.icon;
        return (
          <Tip key={it.value} content={it.disabled ? `${it.label} · ${it.disabled}` : it.label} shortcut={it.shortcut} side="bottom">
            <button
              type="button"
              role="tab"
              aria-selected={active}
              aria-label={it.label}
              aria-disabled={!!it.disabled || undefined}
              tabIndex={active ? 0 : -1}
              onClick={() => !it.disabled && onChange(it.value)}
              className={cn(
                "relative isolate grid size-8 place-items-center rounded-sm outline-none",
                "transition-[color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:not-aria-disabled:scale-[0.94]",
                active ? "text-fg" : "text-fg-subtle hover:not-aria-disabled:text-fg-muted",
                it.disabled && "cursor-not-allowed opacity-35",
                "k-ring",
              )}
            >
              {active && (
                <motion.span
                  layoutId={`itab-${id}`}
                  transition={spring}
                  className="absolute inset-0 -z-10 rounded-sm bg-surface-3 shadow-[0_1px_0_#ffffff10_inset]"
                />
              )}
              <Icon aria-hidden size={16} strokeWidth={1.8} />
            </button>
          </Tip>
        );
      })}
    </div>
  );
}

export function Tabs<T extends string>({
  value,
  onChange,
  items,
  className,
  "aria-label": ariaLabel,
}: Props<T> & { items: TabItem<T>[] }) {
  const id = useId();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const row = useRef<HTMLDivElement>(null);
  // Where the row scrolls because there is no room for all of them, the chosen one is in its middle.
  useEffect(() => {
    const center = () => {
      const el = row.current;
      const tab = el?.querySelector<HTMLElement>("[aria-selected=true]");
      if (el && tab && el.scrollWidth > el.clientWidth) el.scrollTo({ left: tab.offsetLeft - (el.clientWidth - tab.offsetWidth) / 2, behavior: reduce ? "auto" : "smooth" });
    };
    center();
    void document.fonts?.ready.then(center); // on the first page the font comes after the tabs, and is wider
  }, [value, reduce, items.length, className]); // also when a tab comes, or room for something beside them goes
  return (
    <div
      ref={row}
      role="tablist"
      tabIndex={-1}
      aria-label={ariaLabel}
      onKeyDown={(e) => rovingKeys(e, items, value, onChange)}
      className={cn("relative flex items-center gap-3 shadow-[inset_0_-1px_0_var(--color-line)]", className)}
    >
      {items.map((it) => {
        const active = it.value === value;
        const Icon = it.icon;
        return (
          <Tip key={it.value} content={it.disabled} shortcut={it.disabled ? undefined : it.shortcut} side="bottom">
            <button
              type="button"
              role="tab"
              aria-selected={active}
              aria-disabled={!!it.disabled || undefined}
              tabIndex={active ? 0 : -1}
              onClick={() => !it.disabled && onChange(it.value)}
              className={cn(
                "relative inline-flex h-8 shrink-0 items-center gap-1.5 text-[13px] font-medium outline-none",
                "transition-colors duration-[calc(160ms*var(--k-dur,1))] ease-out",
                active ? "text-fg" : "text-fg-subtle hover:not-aria-disabled:text-fg-muted",
                it.disabled && "cursor-not-allowed opacity-40",
                "k-ring",
              )}
            >
              {Icon && <Icon aria-hidden size={14} strokeWidth={1.9} />}
              {it.label}
              {active && (
                <motion.span
                  layoutId={`tab-${id}`}
                  transition={spring}
                  className="absolute inset-x-0 -bottom-px h-0.5 rounded-full bg-fg"
                />
              )}
            </button>
          </Tip>
        );
      })}
    </div>
  );
}
