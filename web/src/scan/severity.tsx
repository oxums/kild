// Severity chips: one per severity with its count, most severe first. A chip
// with findings is a toggle that filters the table; counts use tabular
// figures so a changing number never moves its neighbours.
import { motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { SEVERITIES, type ScanCounts, type Severity } from "./api";

export const sevTone: Record<Severity, string> = {
  critical: "bg-danger/12 text-danger",
  high: "bg-warning/14 text-warning",
  medium: "bg-paused/14 text-paused",
  low: "bg-accent/10 text-accent",
  negligible: "bg-tint/[0.07] text-fg-subtle",
  unknown: "bg-tint/[0.07] text-fg-subtle",
};

export const sevDot: Record<Severity, string> = {
  critical: "bg-danger",
  high: "bg-warning",
  medium: "bg-paused",
  low: "bg-accent",
  negligible: "bg-fg-faint",
  unknown: "bg-fg-faint",
};

export function SeverityChips({ counts, active, onToggle }: { counts: ScanCounts; active?: Severity | null; onToggle?: (s: Severity | null) => void }) {
  const spring = useSpring("snappy");
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a row of toggle chips; a fieldset would bring a legend and a border
    <div className="flex flex-wrap gap-1.5" role="group" aria-label="Findings by severity">
      {SEVERITIES.map((s) => {
        const n = counts[s];
        const on = active === s;
        return (
          <motion.button
            key={s}
            type="button"
            disabled={!n || !onToggle}
            aria-pressed={on}
            onClick={() => onToggle?.(on ? null : s)}
            whileTap={n ? { scale: 0.94 } : undefined}
            transition={spring}
            className={cn(
              "flex h-6 items-center gap-1.5 rounded-full px-2.5 text-xs font-medium capitalize transition-[opacity,box-shadow] duration-150",
              n ? sevTone[s] : "bg-tint/[0.04] text-fg-faint",
              on && "shadow-[inset_0_0_0_1.5px_currentColor]",
              active && !on && n > 0 && "opacity-50",
            )}
          >
            {s}
            <span className="font-mono tabular">{n}</span>
          </motion.button>
        );
      })}
    </div>
  );
}
