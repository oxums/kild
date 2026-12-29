// Segmented control with a spring pill that slides between segments
// (shared layoutId, Motion). Disabled segments stay visible with their reason
// in a tooltip (e.g. "Arrives in P3").
import type { LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useLayoutEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { rovingKeys } from "./roving";
import { Select } from "./select";
import { Tip } from "./tooltip";
import "./ui.css";

/** Whether a segmented control `need` px wide fits `width` px; 0 means not measured yet, so it is shown (and measured) first. */
export const segmentsFit = (need: number, width: number) => need === 0 || need <= width;

/**
 * A segmented control that becomes a pop-up select when its segments don't fit
 * the width it has, so no option is ever cut off (Apple HIG: segments stay
 * equally legible; a pop-up button holds what doesn't fit). Both sit in one
 * 32 px row, and the swap is decided in a layout effect, before paint: no shift.
 */
export function FitSegmented<T extends string>({
  value,
  onChange,
  items,
  disabled,
  placeholder,
  "aria-label": ariaLabel,
}: {
  value: T;
  onChange: (v: T) => void;
  items: { value: T; label: string; title?: string }[];
  disabled?: boolean;
  placeholder?: string;
  "aria-label"?: string;
}) {
  const box = useRef<HTMLDivElement>(null);
  const seg = useRef<HTMLDivElement>(null);
  const [need, setNeed] = useState(0);
  const [width, setWidth] = useState(0);
  const fits = segmentsFit(need, width);
  const key = items.map((i) => i.label).join("\u0000");
  // New labels: show the segments again so they are measured anew.
  const [lastKey, setLastKey] = useState(key);
  if (key !== lastKey) {
    setLastKey(key);
    setNeed(0);
  }
  // Measured while shown, once its box has a width (a hidden box is 0 wide).
  useLayoutEffect(() => {
    if (need === 0 && width > 0 && seg.current) setNeed(seg.current.offsetWidth);
  }, [need, width]);
  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    const read = () => setWidth(el.clientWidth);
    read();
    const ro = new ResizeObserver(read);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return (
    <div ref={box} className="flex h-8 min-w-0 items-center">
      {fits ? (
        <div ref={seg} className="w-max">
          <Segmented size="sm" aria-label={ariaLabel} value={value} onChange={(v) => !disabled && onChange(v)} items={items.map((i) => ({ ...i, disabled: disabled ? "Read only" : undefined }))} />
        </div>
      ) : (
        <Select aria-label={ariaLabel} value={value} onChange={onChange} items={items} disabled={disabled} placeholder={placeholder} className="w-full" />
      )}
    </div>
  );
}

export interface SegmentedItem<T extends string> {
  value: T;
  label?: string;
  icon?: LucideIcon;
  disabled?: string;
  title?: string;
  /** Every shortcut that picks it, for its tooltip. */
  shortcut?: string[][];
  /** Something waits there: a dot in the corner, which moves nothing. Say what in title. */
  dot?: boolean;
}

export function Segmented<T extends string>({
  value,
  onChange,
  items,
  size = "md",
  showLabel = "all",
  className,
  reselect,
  "aria-label": ariaLabel,
}: {
  value: T;
  onChange: (v: T) => void;
  items: SegmentedItem<T>[];
  /** Clicking the selected item calls onChange too (navigation: back to the section's start). */
  reselect?: boolean;
  size?: "sm" | "md" | "lg";
  showLabel?: "all" | "active";
  className?: string;
  "aria-label"?: string;
}) {
  const id = useId();
  const spring = useSpring("snappy");
  return (
    <div
      role="radiogroup"
      tabIndex={-1}
      aria-label={ariaLabel}
      onKeyDown={(e) => rovingKeys(e, items, value, onChange)}
      className={cn(
        "inline-flex items-center gap-0.5 rounded-full bg-surface p-0.5 shadow-[0_0_0_1px_var(--color-line)]",
        size === "lg" && "h-9 p-[3px]",
        className,
      )}
    >
      {items.map((it) => {
        const active = it.value === value;
        // Nothing selected (a page outside every option): the first enabled option keeps the group in the tab order.
        const tabStop = active || (!items.some((x) => x.value === value) && it === items.find((x) => !x.disabled));
        const Icon = it.icon;
        const labelShown = !!it.label && (showLabel === "all" || active || !Icon);
        const tip = it.disabled || (!labelShown ? (it.title ?? it.label) : it.title);
        return (
          <Tip key={it.value} content={tip} shortcut={it.disabled ? undefined : it.shortcut} side="bottom">
            <button
              type="button"
              // a button with role=radio is the APG radio-group pattern
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
              role="radio"
              aria-checked={active}
              aria-label={it.dot && it.title ? it.title : (it.label ?? it.title)}
              aria-disabled={!!it.disabled || undefined}
              tabIndex={tabStop ? 0 : -1}
              onClick={() => !it.disabled && (!active || reselect) && onChange(it.value)}
              className={cn(
                "relative isolate inline-flex items-center justify-center rounded-full font-medium outline-none select-none",
                "transition-[color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:not-aria-disabled:scale-[0.96]",
                size === "sm" ? "h-6 px-2 text-xs" : size === "lg" ? "h-[30px] px-3 text-[13px]" : "h-7 px-3 text-[13px]",
                Icon && !labelShown && (size === "sm" ? "w-6 px-0" : size === "lg" ? "w-[30px] px-0" : "w-7 px-0"),
                active ? "text-fg" : "text-fg-subtle hover:not-aria-disabled:text-fg-muted",
                it.disabled && "cursor-not-allowed opacity-40",
                "k-ring",
              )}
            >
              {active && (
                <motion.span
                  layoutId={`seg-${id}`}
                  transition={spring}
                  className="absolute inset-0 -z-10 rounded-full bg-surface-3 shadow-[0_1px_0_#ffffff0d_inset]"
                />
              )}
              {it.dot && <span aria-hidden className="absolute top-1 right-1 size-1.5 rounded-full bg-accent" />}
              {Icon && <Icon aria-hidden size={size === "sm" ? 13 : size === "lg" ? 15 : 14} strokeWidth={1.9} className="shrink-0" />}
              {showLabel === "active" && Icon ? (
                <AnimatePresence initial={false}>
                  {labelShown && (
                    <motion.span
                      initial={{ width: 0, opacity: 0, filter: "blur(2px)" }}
                      animate={{ width: "auto", opacity: 1, filter: "blur(0px)" }}
                      exit={{ width: 0, opacity: 0, filter: "blur(2px)" }}
                      transition={spring}
                      className="overflow-hidden whitespace-nowrap"
                    >
                      <span className="pl-1.5">{it.label}</span>
                    </motion.span>
                  )}
                </AnimatePresence>
              ) : (
                labelShown && <span className={cn("whitespace-nowrap", Icon && "pl-1.5")}>{it.label}</span>
              )}
            </button>
          </Tip>
        );
      })}
    </div>
  );
}
