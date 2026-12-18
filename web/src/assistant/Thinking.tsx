// The assistant's "Thinking" line: a loading.dev stencil and a shimmering
// label for as long as the answer streams. When a tool starts, the spinner
// flips to that tool's kind (logic.ts toolSpinner) for
// ui.assistant.tool_spinner_duration, and a newer call restarts it. The flip
// is a trapdoor: the old icon falls back on a hinge at its bottom edge while
// the new one swings down from its top edge, in a fixed 16px box under
// perspective (transform and opacity only, so nothing moves around it);
// reduced motion crossfades. It stays mounted the whole answer, so neither the
// shimmer nor the spinner restarts as tokens stream in.
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Spinner } from "@/ui/spinners";
import { toolSpinner, type ToolUI } from "./logic";

export function Thinking({ tools }: { tools: readonly ToolUI[] }) {
  const ms = useSetting("ui.assistant.tool_spinner_duration");
  const reduce = useReduce();
  const spring = useSpring("snappy");
  const last = tools[tools.length - 1];
  // The call seen last and the one flashing; a call already there when this mounts doesn't flash.
  const [seen, setSeen] = useState(last?.id);
  const [flash, setFlash] = useState<{ name: string }>(); // a new object per call restarts the timer
  if (last?.id !== seen) {
    setSeen(last?.id);
    setFlash(last && ms > 0 ? { name: last.name } : undefined);
  }
  useEffect(() => {
    if (!flash) return;
    const t = setTimeout(() => setFlash(undefined), ms);
    return () => clearTimeout(t);
  }, [flash, ms]);
  const { kind, label } = toolSpinner(flash?.name);

  return (
    <output className="flex h-7 items-center gap-1.5 text-[12.5px] text-fg-subtle">
      <span className="relative size-4 shrink-0" style={{ perspective: 48 }}>
        <AnimatePresence initial={false}>
          <motion.span
            key={kind}
            initial={reduce ? { opacity: 0 } : { opacity: 0, rotateX: -90, originY: 0 }}
            animate={{ opacity: 1, rotateX: 0 }}
            exit={reduce ? { opacity: 0 } : { opacity: 0, rotateX: 90, originY: 1, transition: { ...spring, originY: { duration: 0 } } }}
            transition={spring}
            className="absolute inset-0 grid place-items-center"
          >
            <Spinner kind={kind} size={16} />
          </motion.span>
        </AnimatePresence>
      </span>
      <span aria-hidden className="k-glimmer">
        Thinking
      </span>
      <span className="sr-only">{label}</span>
    </output>
  );
}
