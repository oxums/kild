// How a sandbox last started, on its row: an icon for where it came from and
// the time (D359). The slot has its width before there is anything to say, so
// a start that finishes moves nothing.
import { Play, Snowflake, Zap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useSpring } from "@/lib/motion";
import { bootTime } from "@/lib/pull-format";
import { Tip } from "@/ui/tooltip";
import type { Sandbox } from "./api";
import { startWords } from "./logic";

const ICON = { cold: Snowflake, snapshot: Zap, pool: Zap, resume: Play } as const;

export function StartBadge({ s }: { s: Sandbox }) {
  const spring = useSpring("bouncy");
  const words = startWords(s);
  const Icon = s.startedFrom && ICON[s.startedFrom];
  return (
    <span className="relative flex h-4 w-15 shrink-0 justify-end">
      <AnimatePresence initial={false} mode="popLayout">
        {words && Icon && (
          <motion.span
            key={`${s.startedFrom} ${s.startMs}`}
            className="flex"
            initial={{ opacity: 0, scale: 0.8 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.8 }}
            transition={spring}
          >
            <Tip content={words}>
              <span className="inline-flex items-center gap-1 text-2xs leading-4 text-fg-subtle tabular-nums">
                <Icon aria-hidden size={10} />
                <span aria-hidden>{s.startMs ? bootTime(s.startMs) : ""}</span>
                <span className="sr-only">{words}</span>
              </span>
            </Tip>
          </motion.span>
        )}
      </AnimatePresence>
    </span>
  );
}
