// A booting sandbox (D150): the trace spinner fills as its image downloads and
// spins again while it extracts and starts; one fixed-height line under it says
// how far the pull is ("142/380 MB · 12 MB/s"), then "Extracting…", "Starting…".
//
// Follows: Apple HIG "Progress indicators" (determinate when the work is
// quantifiable, indeterminate otherwise, switching to determinate once it is),
// Docker's pull output (bytes downloaded over the layer size, then Extracting),
// and Harrison et al., "Rethinking the Progress Bar" (UIST 2007): the bar only
// fills while every layer size is known, so it never moves backwards.
import { AnimatePresence, motion } from "motion/react";
import type { ImagePull } from "@/api/types";
import { bootLabel, bootProgress } from "@/lib/pull-format";
import { useReduce, useSpring } from "@/lib/motion";
import { fromPullView, usePull } from "@/live/pull";
import { SpinnerTrace } from "@/ui/spinners";
import type { Sandbox } from "./api";

/** A starting sandbox's image pull: live sandbox.pull events, else what the list or get returned. */
export function useBootPull(s: Sandbox): ImagePull | undefined {
  const creating = s.state === "creating";
  const live = usePull(creating ? s.id : undefined);
  if (!creating) return undefined;
  return live ?? (s.pull ? fromPullView(s.pull) : undefined);
}

export function BootSpinner({ s, size }: { s: Sandbox; size: number }) {
  return <SpinnerTrace size={size} className="text-building" progress={bootProgress(useBootPull(s))} />;
}

/** What it does now, in one line that keeps its height; a new phase swaps in with a spring. */
export function BootLine({ s }: { s: Sandbox }) {
  const p = useBootPull(s);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const bytesShown = p?.phase === "downloading" && p.totalBytes > 0;
  let label = bootLabel(p);
  if (label === "Starting…" && s.fromSnapshot) label = "Restoring the snapshot…";
  // The byte count ticks twice a second: one key for all of it, so only phase changes animate.
  const key = bytesShown ? "bytes" : label;
  return (
    <div className="relative h-4 w-72 overflow-hidden text-2xs leading-4 text-fg-subtle tabular-nums">
      <AnimatePresence initial={false}>
        <motion.span
          key={key}
          aria-hidden
          className="absolute inset-0 truncate text-center"
          initial={{ opacity: 0, y: reduce ? 0 : 8 }}
          animate={{ opacity: 1, y: 0 }}
          exit={{ opacity: 0, y: reduce ? 0 : -8 }}
          transition={spring}
        >
          {label}
        </motion.span>
      </AnimatePresence>
      <span className="sr-only" aria-live="polite">
        {bytesShown ? "Pulling the image" : label}
      </span>
    </div>
  );
}
