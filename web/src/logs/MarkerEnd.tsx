// What a marked log line draws: the skull or check mark a [kild:killed] or [kild:done] line starts with, and
// the end slot of a timed marker: a step's spinner and stopwatch, a wait's
// countdown (a spinner past zero), a health check's time-left bar. The slot
// has a fixed width, so nothing on the line moves as numbers tick or the
// widget comes and goes. Only running markers tick, each on its own timer
// (ui.logs.marker_tick); a finished one is computed from line timestamps.
import { CircleCheck, Skull } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { serverNow } from "@/live/client";
import { useSetting } from "@/settings/store";
import { SpinnerClassic } from "@/ui/spinners";
import { formatElapsed, formatLeft, markerState, type Marker } from "./markers";

/** A line this young when its row mounts pops in; older rows (scrolled back into view) just appear. */
const FRESH_MS = 1500;

function useNow(running: boolean): number {
  const tick = useSetting("ui.logs.marker_tick");
  const [now, setNow] = useState(serverNow);
  useEffect(() => {
    if (!running) return;
    const t = setInterval(() => setNow(serverNow()), Math.max(16, tick));
    return () => clearInterval(t);
  }, [running, tick]);
  return running ? now : 0;
}

export function MarkerEnd({ marker, start, end }: { marker: Marker; start: number; end: number }) {
  const running = end === Infinity;
  const ticks = running && (marker.kind === "step" || marker.kind === "wait");
  const now = useNow(ticks);
  const [fresh] = useState(() => serverNow() - start < FRESH_MS);
  const spring = useSpring("bouncy");
  const hidden = useReduce() ? { opacity: 0 } : { opacity: 0, scale: 0.6 }; // reduced motion: fades only
  const st = markerState(marker, start, end, ticks ? now : serverNow());
  const pop = { initial: fresh ? hidden : false, animate: { opacity: 1, scale: 1 }, exit: hidden, transition: spring } as const;
  return (
    // Fixed width, right-aligned, tabular digits: ticking numbers never shift the line.
    <span aria-hidden className="ml-auto flex w-[11ch] shrink-0 items-center justify-end gap-1.5 self-start pl-2 tabular select-none">
      <AnimatePresence initial={false} mode="popLayout">
        {(st.show === "spinner" || (st.show === "stopwatch" && st.running)) && (
          <motion.span key="spin" {...pop} className="grid place-items-center">
            <SpinnerClassic size={10} />
          </motion.span>
        )}
        {st.show === "stopwatch" && (
          <motion.span key="watch" {...pop} className={cn("transition-colors duration-300", st.running ? "text-ram" : "text-fg-subtle")} title={st.running ? "Running" : "How long this step took"}>
            {formatElapsed(st.ms)}
          </motion.span>
        )}
        {st.show === "countdown" && (
          <motion.span key="count" {...pop} title="Estimated wait left">
            {formatLeft(st.ms)}
          </motion.span>
        )}
        {st.show === "bar" && (
          <motion.span key="bar" {...pop} className="flex items-center gap-1.5" title={`${formatLeft(st.left)} left for the health check`}>
            <Bar fraction={st.fraction} left={st.left} />
          </motion.span>
        )}
      </AnimatePresence>
    </span>
  );
}

/** A time-left bar that drains on the compositor (one WAAPI animation, no re-renders). */
function Bar({ fraction, left }: { fraction: number; left: number }) {
  const fill = useRef<HTMLSpanElement>(null);
  useEffect(() => {
    const a = fill.current?.animate([{ transform: `scaleX(${fraction})` }, { transform: "scaleX(0)" }], { duration: Math.max(1, left), easing: "linear", fill: "forwards" });
    return () => a?.cancel();
  }, [fraction, left]);
  return (
    <span className="relative h-1 w-12 overflow-hidden rounded-full bg-warning/20">
      <span ref={fill} className="absolute inset-0 origin-left rounded-full bg-warning" style={{ transform: `scaleX(${fraction})` }} />
    </span>
  );
}

/** What a [kild:killed] or [kild:done] line starts with: a skull, a check mark. */
export function MarkerIcon({ kind, start }: { kind: "killed" | "done"; start: number }) {
  const Icon = kind === "killed" ? Skull : CircleCheck;
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const [fresh] = useState(() => serverNow() - start < FRESH_MS);
  return (
    <motion.span
      initial={fresh ? (reduce ? { opacity: 0 } : { opacity: 0, scale: 0.6, rotate: -12 }) : false}
      animate={{ opacity: 1, scale: 1, rotate: 0 }}
      transition={spring}
      className="mr-1 inline-block align-[-2px] select-none"
      aria-hidden // the line's own text says it
    >
      <Icon size={12} strokeWidth={2} />
    </motion.span>
  );
}
