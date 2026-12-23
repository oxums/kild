// A two-step dialog's pages, pushed like a navigation stack: forward slides in
// from the right, back from the left, on the bouncy spring with a 2px blur to
// bridge the crossfade (Emil Kowalski, "Use blur to mask imperfect transitions").
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";

export function Pages({ page, dir, focus, className, children }: { page: string; dir: 1 | -1; /** Selector of the field each page focuses as it comes in. */ focus: string; className?: string; children: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const dx = reduce ? 0 : 48;
  return (
    <div className={cn("relative h-full", className)}>
      <AnimatePresence initial={false} mode="popLayout" custom={dir}>
        <motion.div
          key={page}
          // Not at once: a dialog opening in the same commit first notes what had the focus, to give it back when it closes.
          ref={(el) => queueMicrotask(() => el?.querySelector<HTMLElement>(focus)?.focus({ preventScroll: true }))}
          custom={dir}
          className="absolute inset-0 flex flex-col"
          variants={{
            in: (d: number) => ({ x: d * dx, opacity: 0, filter: "blur(2px)" }),
            on: { x: 0, opacity: 1, filter: "blur(0px)" },
            out: (d: number) => ({ x: -d * dx, opacity: 0, filter: "blur(2px)", transition: { duration: 0.12 } }),
          }}
          initial="in"
          animate="on"
          exit="out"
          transition={spring}
        >
          {children}
        </motion.div>
      </AnimatePresence>
    </div>
  );
}
