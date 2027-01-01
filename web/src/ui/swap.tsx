// Content that changes in place: a height that springs, and one state that
// fades into the next.
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { useReduce, useSpring } from "@/lib/motion";
import { HOLD } from "./in-order";

/** Animates a height with a spring as its content changes, so states never jump. */
export function AutoHeight({ children }: { children: ReactNode }) {
  const inner = useRef<HTMLDivElement>(null);
  const [h, setH] = useState<number | "auto">("auto");
  const spring = useSpring("snappy");
  useEffect(() => {
    const el = inner.current;
    if (!el) return;
    // While it loads it has the height of whatever is in it: what follows waits for that (inOrder), so the answer springs nowhere.
    const ro = new ResizeObserver(() => setH(el.querySelector(HOLD) ? "auto" : el.offsetHeight));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return (
    // The 4px bleed keeps focus rings inside the clip. Clip, not hidden: a focused child can't scroll it sideways.
    <motion.div initial={false} animate={{ height: h }} transition={spring} className="-m-1 overflow-clip [overflow-clip-margin:2px]">
      <div ref={inner} className="p-1">
        {children}
      </div>
    </motion.div>
  );
}

/** Cross-fades one state into the next; the old one leaves the flow at once so AutoHeight sees the new height. */
export function Swap({ k, children }: { k: string; children: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence mode="popLayout" initial={false}>
      <motion.div
        key={k}
        initial={{ opacity: 0, scale: reduce ? 1 : 0.97, filter: reduce ? "none" : "blur(2px)" }}
        animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
        exit={{ opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }}
        transition={spring}
      >
        {children}
      </motion.div>
    </AnimatePresence>
  );
}
