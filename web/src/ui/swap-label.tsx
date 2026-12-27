// A label that changes words in place: every variant sits in the same grid
// cell, invisible, so the cell is always as wide as the widest and nothing
// around it moves (fix-layout-shift: reserve the final size); the active one
// crossfades with a slight rise and blur, which bridges the two words into
// one motion (Emil Kowalski, "Use blur to mask imperfect transitions").
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";

/** `align`: where a narrower variant stands in the cell (a class; default: centered). */
export function SwapLabel<K extends string>({ active, items, align = "justify-items-center" }: { active: K; items: Record<K, ReactNode>; align?: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <span className={cn("inline-grid items-center", align)}>
      {(Object.keys(items) as K[]).map((k) => (
        <span key={k} aria-hidden className="invisible inline-flex items-center gap-1.5 [grid-area:1/1]">
          {items[k]}
        </span>
      ))}
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={active}
          className="inline-flex items-center gap-1.5 [grid-area:1/1]"
          initial={{ opacity: 0, y: reduce ? 0 : 6, filter: "blur(2px)" }}
          animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
          exit={{ opacity: 0, y: reduce ? 0 : -6, filter: "blur(2px)", transition: { duration: 0.12 } }}
          transition={spring}
        >
          {items[active]}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}
