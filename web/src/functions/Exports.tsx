// What a compiled component (f/wasm) answers, as small chips beside its runner:
// HTTP, Schedule, Queue. The runner reads them from the deployed component; a
// trigger without a chip reaches the component as an HTTP POST.
import { CalendarClock, Globe, Inbox } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useReduce, useSpring } from "@/lib/motion";
import { Tip } from "@/ui/tooltip";

const CHIPS = [
  { key: "http", icon: Globe, label: "HTTP", tip: "It exports a wasi:http handler: every request runs it." },
  { key: "schedule", icon: CalendarClock, label: "Schedule", tip: "It exports kild:function/schedule: its schedules call scheduled() directly." },
  { key: "queue", icon: Inbox, label: "Queue", tip: "It exports kild:function/queue: its batches call queue() directly, and it can hand back single messages." },
];

export function Exports({ exports }: { exports: readonly string[] | null | undefined }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <ul aria-label="Exports" className="flex min-w-0 items-center gap-1 overflow-hidden p-px empty:hidden">
      <AnimatePresence initial={false}>
        {CHIPS.filter((c) => exports?.includes(c.key)).map(({ key, icon: I, label, tip }) => (
          <motion.li key={key} initial={{ opacity: 0, scale: reduce ? 1 : 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.9 }} transition={spring} className="shrink-0">
            <Tip content={tip}>
              <span className="flex h-5 items-center gap-1 rounded-full bg-tint/[0.05] px-2 text-2xs text-fg-muted">
                <I size={11} aria-hidden />
                {label}
              </span>
            </Tip>
          </motion.li>
        ))}
      </AnimatePresence>
    </ul>
  );
}
