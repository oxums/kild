// A sleeping service's panel shows this strip above its tabs: the moon, why it
// sleeps (the server's message) and Wake now as the primary action. While a
// wake is under way it reads "Waking up…" with the classic spinner. It folds
// in and out with a spring (a state change, not a load: nothing jumps on open).
import { Moon, Sun } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { Resource } from "@/api/types";
import { useReduce, useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { SpinnerClassic } from "@/ui/spinners";
import { isWaking } from "./logic";
import { wakeNow } from "./ops";

export function SleepBanner({ envId, resource }: { envId: string; resource: Resource }) {
  const sleeping = resource.status?.state === "sleeping";
  const waking = isWaking(resource);
  const spring = useSpring("gentle");
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  // "Sleeping: no traffic for 10m0s. …" → "No traffic for 10m0s. …"; "Sleeping (put to sleep by hand). …" → "Put to sleep by hand. …"
  const message =
    resource.status?.message
      ?.replace(/^Sleeping:\s*/i, "")
      .replace(/^Sleeping \((.+?)\)\.?\s*/i, "$1. ")
      .replace(/^./, (c) => c.toUpperCase()) || "The next request or TCP connection wakes it.";
  return (
    <AnimatePresence initial={false}>
      {sleeping && (
        <motion.div
          key="sleep"
          initial={{ height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={{ height: 0, opacity: 0 }}
          transition={spring}
          className="-mx-1 shrink-0 overflow-hidden px-1"
        >
          <div className="mb-0.5 flex items-center gap-3 rounded-[12px] bg-[color-mix(in_oklab,var(--color-live)_7%,var(--color-surface))] px-3 py-2.5 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_22%,transparent)]">
            <span className="grid size-7 shrink-0 place-items-center rounded-full bg-live/12 text-live">
              <AnimatePresence initial={false} mode="popLayout">
                <motion.span
                  key={waking ? "waking" : "moon"}
                  className="grid place-items-center"
                  initial={{ scale: 0.5, opacity: 0, rotate: reduce ? 0 : -30 }}
                  animate={{ scale: 1, opacity: 1, rotate: 0 }}
                  exit={{ scale: 0.5, opacity: 0 }}
                  transition={bouncy}
                >
                  {waking ? <SpinnerClassic size={14} /> : <Moon size={14} strokeWidth={2} aria-hidden />}
                </motion.span>
              </AnimatePresence>
            </span>
            <div className="min-w-0 flex-1">
              <div className="text-[13px] leading-5 font-medium text-fg">{waking ? "Waking up…" : "Sleeping"}</div>
              <div className="truncate text-xs leading-4 text-fg-muted" title={resource.status?.message}>
                {waking ? "Starting its replicas; waiting requests are answered once it serves." : message}
              </div>
            </div>
            {/* Not disabled while waking: a second wake joins the same one on the server (wakeOnce), and the busy state blocks double clicks. */}
            <Button size="sm" variant="primary" icon={Sun} onClick={() => wakeNow(envId, resource.id)}>
              Wake now
            </Button>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}
