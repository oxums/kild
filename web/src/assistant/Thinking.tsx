// The assistant's "Thinking" line: a loading.dev stencil and a shimmering
// label for as long as the answer streams. When a tool starts, the spinner
// flips to that tool's kind (logic.ts toolSpinner) for
// ui.assistant.tool_spinner_duration, and a newer call restarts it. The flip
// is a trapdoor: both faces hinge on the top edge of a fixed 16px box under
// perspective; the old one falls away (snappy spring, its back face hidden)
// and the new one swings in after it with the bouncy spring, so the two never
// blur into a crossfade. Each call is its own key, so a tool of the same kind
// (most get-* tools keep the stencil) still flips. Transform and opacity only,
// so nothing moves around it; reduced motion crossfades. It stays mounted the
// whole answer, so neither the shimmer nor the spinner restarts as tokens
// stream in.
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Spinner } from "@/ui/spinners";
import { toolSpinner, type ToolUI } from "./logic";

/** word: what it does instead, for as long as a tool runs. */
export function Thinking({ tools, word = "Thinking" }: { tools: readonly ToolUI[]; word?: string }) {
  const ms = useSetting("ui.assistant.tool_spinner_duration");
  const reduce = useReduce();
  const fall = useSpring("snappy");
  const swing = useSpring("bouncy");
  const last = tools[tools.length - 1];
  // The call seen last and the one flashing; a call already there when this mounts doesn't flash.
  const [seen, setSeen] = useState(last?.id);
  const [flash, setFlash] = useState<{ id: string; name: string }>(); // a new object per call restarts the timer
  if (last?.id !== seen) {
    setSeen(last?.id);
    setFlash(last && ms > 0 ? { id: last.id, name: last.name } : undefined);
  }
  useEffect(() => {
    if (!flash) return;
    const t = setTimeout(() => setFlash(undefined), ms);
    return () => clearTimeout(t);
  }, [flash, ms]);
  const { kind, label } = toolSpinner(flash?.name);

  return (
    <output className="flex h-7 items-center gap-1.5 text-[12.5px] text-fg-subtle">
      <span className="relative size-4 shrink-0" style={{ perspective: 64 }}>
        <AnimatePresence initial={false}>
          <motion.span
            key={flash ? `tool:${flash.id}` : "idle"}
            initial={reduce ? { opacity: 0 } : { opacity: 0, rotateX: -90 }}
            animate={reduce ? { opacity: 1 } : { opacity: 1, rotateX: 0 }}
            // The new face waits until the old one is about edge-on (half its spring).
            transition={reduce ? fall : { ...swing, delay: (fall.duration ?? 0) / 2 }}
            exit={reduce ? { opacity: 0 } : { opacity: 0, rotateX: 90, transition: fall }}
            style={reduce ? undefined : { originY: 0, backfaceVisibility: "hidden" }}
            className="absolute inset-0 grid place-items-center"
          >
            <Spinner kind={kind} size={16} />
          </motion.span>
        </AnimatePresence>
      </span>
      <span aria-hidden className="k-glimmer">
        {word}
      </span>
      <span className="sr-only">{label}</span>
    </output>
  );
}
