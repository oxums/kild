// The rotation stepper: five fixed-height rows (Create, Switch, Redeploy,
// Verify, Retire old), vertical as Carbon's progress indicator recommends for
// reading. The same rows preview the plan before a rotation starts and then
// show its progress, so the dialog keeps its height when it turns over. Each
// marker swaps with a spring; the connector fills as steps finish.
import { Ban, Check, Hourglass, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { SpinnerClassic } from "@/ui/spinners";
import { Truncated } from "@/ui/tooltip";
import type { VisualKey, VisualState, VisualStep } from "./logic";

const tone: Record<VisualState, string> = {
  pending: "text-fg-faint shadow-[inset_0_0_0_1.5px_var(--color-line-strong)]",
  active: "text-building",
  waiting: "bg-warning/15 text-warning",
  done: "bg-live/15 text-live",
  failed: "bg-danger/15 text-danger",
  cancelled: "bg-tint/[0.08] text-fg-subtle",
};

function Marker({ state }: { state: VisualState }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <span className="relative grid size-5 shrink-0 place-items-center">
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={state}
          initial={{ opacity: 0, scale: reduce ? 1 : 0.4 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.6, transition: { duration: 0.1 } }}
          transition={spring}
          className={cn("absolute inset-0 grid place-items-center rounded-full", tone[state])}
        >
          {state === "active" ? (
            <SpinnerClassic size={14} />
          ) : state === "done" ? (
            <Check size={12} strokeWidth={2.75} />
          ) : state === "failed" ? (
            <X size={12} strokeWidth={2.75} />
          ) : state === "waiting" ? (
            <Hourglass size={11} strokeWidth={2.25} />
          ) : state === "cancelled" ? (
            <Ban size={11} strokeWidth={2.25} />
          ) : (
            <span className="size-1.5 rounded-full bg-current" />
          )}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

const stateWord: Partial<Record<VisualState, string>> = { waiting: "waiting", failed: "failed", cancelled: "cancelled" };

export function Stepper({ steps, details }: { steps: VisualStep[]; details: Partial<Record<VisualKey, ReactNode>> }) {
  return (
    <ol className="flex flex-col" aria-label="Rotation steps">
      {steps.map((s, i) => (
        <li key={s.key} className="relative flex h-11 gap-3" aria-current={s.state === "active" || s.state === "waiting" ? "step" : undefined}>
          {i < steps.length - 1 && (
            <span aria-hidden className="absolute top-[26px] bottom-[-2px] left-[9.25px] w-[1.5px] overflow-hidden rounded-full bg-line">
              <span className={cn("block h-full w-full origin-top bg-live/60 transition-transform duration-500 ease-out", s.state === "done" ? "scale-y-100" : "scale-y-0")} />
            </span>
          )}
          <span className="pt-0.5">
            <Marker state={s.state} />
          </span>
          <div className="min-w-0 flex-1">
            <div className="flex h-5 items-center gap-2">
              <span className={cn("text-[13px] font-medium transition-colors duration-200", s.state === "pending" ? "text-fg-muted" : "text-fg")}>{s.label}</span>
              {s.key === "redeploy" && s.wave && s.state !== "pending" && (
                <span className="tabular rounded-full bg-tint/[0.06] px-1.5 font-mono text-[10px] leading-4 text-fg-subtle">
                  {s.wave.n}/{s.wave.m}
                </span>
              )}
              {stateWord[s.state] && <span className={cn("text-2xs", s.state === "failed" ? "text-danger" : s.state === "waiting" ? "text-warning" : "text-fg-subtle")}>{stateWord[s.state]}</span>}
            </div>
            <Truncated className="block text-2xs leading-4 text-fg-subtle">{details[s.key] ?? " "}</Truncated>
          </div>
        </li>
      ))}
    </ol>
  );
}
