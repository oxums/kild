// Small pieces shared by the queue card and panel.
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { sparkPath } from "./logic";

/**
 * A number that rolls when it changes: the old value leaves upwards, the new
 * one rises in, bridged by a 2px blur (Emil Kowalski, "blur to mask imperfect
 * transitions"). The caller gives the box a fixed width in ch and tabular
 * figures, so a new value never moves anything around it.
 */
export function Tick({ value, className }: { value: string; className?: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const d = reduce ? 0 : 5;
  return (
    <span className={cn("relative inline-grid overflow-hidden tabular", className)}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={value}
          className="[grid-area:1/1]"
          initial={{ opacity: 0, y: d, filter: "blur(2px)" }}
          animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
          exit={{ opacity: 0, y: -d, filter: "blur(2px)", transition: { duration: 0.12 } }}
          transition={spring}
        >
          {value}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** The depth graph: always `points` points, so each new sample morphs the line with a spring instead of redrawing it. */
export function DepthSpark({ values, points, className, color = "var(--color-queued)" }: { values: readonly number[]; points: number; className?: string; color?: string }) {
  const spring = useSpring("gentle");
  const W = 100;
  const H = 32;
  const line = sparkPath(values, points, W, H);
  return (
    <svg viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none" aria-hidden className={cn("block overflow-visible", className)}>
      <motion.path initial={false} animate={{ d: `${line} L${W} ${H} L0 ${H} Z` }} transition={spring} fill={color} fillOpacity={0.14} stroke="none" />
      <motion.path initial={false} animate={{ d: line }} transition={spring} fill="none" stroke={color} strokeWidth={1.5} vectorEffect="non-scaling-stroke" strokeLinejoin="round" />
    </svg>
  );
}
