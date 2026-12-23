// Small pieces shared by the backup screens: state dots, tier chips, the
// restore-test badge, what/why/fix cards and the restore stepper.
import { AlertTriangle, Check, Minus, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { ago, duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip, Truncated } from "@/ui/tooltip";
import { STEP_LABEL, testRunning, toneBg, type Tone } from "./logic";
import type { Backup, Problem, StepState } from "./types";

/** Now, refreshed every `ms`, for relative times ("in 5m") that stay right without impure renders. */
export function useNow(ms = 30_000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(t);
  }, [ms]);
  return now;
}

/** A state dot; running ones breathe (opacity only, so nothing moves). */
export function StateDot({ tone, className }: { tone: Tone; className?: string }) {
  return (
    <span className={cn("relative grid size-2 shrink-0 place-items-center", className)} aria-hidden>
      {tone === "building" && <span className={cn("absolute inset-[-3px] animate-ping rounded-full opacity-40", toneBg[tone])} />}
      <span className={cn("size-2 rounded-full", toneBg[tone])} />
    </span>
  );
}

const TIER_STYLE: Record<string, string> = {
  monthly: "bg-ram/15 text-ram",
  weekly: "bg-cpu/15 text-cpu",
  daily: "bg-live/12 text-live",
  hourly: "bg-tint/[0.07] text-fg-muted",
};

export function TierChips({ tiers }: { tiers: string[] }) {
  const spring = useSpring("bouncy");
  return (
    <span className="flex shrink-0 items-center gap-1">
      <AnimatePresence initial={false}>
        {tiers.map((t) => (
          <motion.span
            key={t}
            layout
            initial={{ opacity: 0, scale: 0.8 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.8 }}
            transition={spring}
            className={cn("rounded-full px-1.5 text-[10px] leading-4 font-medium", TIER_STYLE[t] ?? TIER_STYLE.hourly)}
          >
            {t}
          </motion.span>
        ))}
      </AnimatePresence>
    </span>
  );
}

export function RestoreTestBadge({ test }: { test: Backup["restoreTest"] }) {
  if (!test) return null;
  const ok = test.state === "passed";
  const running = testRunning(test);
  return (
    <Tip content={running ? test.message || "Restore test queued" : `Restore test ${ok ? "passed" : "failed"} ${ago(test.at)} in ${duration(test.durationMs)}: ${test.message}`}>
      <span
        className={cn(
          "inline-flex h-4 shrink-0 items-center gap-0.5 rounded-full px-1.5 font-mono text-[10px] tabular",
          running ? "bg-building/15 text-building" : ok ? "bg-live/12 text-live" : "bg-crashed/15 text-crashed",
        )}
      >
        {running ? <SpinnerClassic size={9} /> : ok ? <Check size={9} strokeWidth={3} /> : <X size={9} strokeWidth={3} />}
        {running ? "testing" : ago(test.at).replace(" ago", "")}
      </span>
    </Tip>
  );
}

/** An error the way every Kild error reads: what happened, why, and the exact fix. */
export function ProblemCard({ problem, actions, className }: { problem: Problem; actions?: ReactNode; className?: string }) {
  return (
    <div role="alert" className={cn("rounded-md bg-crashed/8 p-3 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_30%,transparent)]", className)}>
      <div className="flex items-start gap-2">
        <AlertTriangle size={14} className="mt-0.5 shrink-0 text-crashed" aria-hidden />
        <div className="min-w-0 flex-1 text-xs wrap-anywhere">
          <p className="font-medium text-fg">{problem.what}</p>
          {problem.why && <p className="mt-0.5 text-pretty text-fg-muted">{problem.why}</p>}
          {problem.fix && <Fix text={problem.fix} />}
        </div>
      </div>
      {actions && <div className="mt-2.5 flex justify-end gap-2">{actions}</div>}
    </div>
  );
}

/** The fix line; `code` spans in backticks render as copyable mono. */
function Fix({ text }: { text: string }) {
  const parts = text.split(/(`[^`]+`)/);
  return (
    <p className="mt-1.5 text-pretty text-fg">
      <span className="text-fg-subtle">Fix: </span>
      {parts.map((p, i) =>
        p.startsWith("`") ? (
          <code key={i} className="rounded-[4px] bg-surface-3 px-1 font-mono text-[11px] text-fg select-all">
            {p.slice(1, -1)}
          </code>
        ) : (
          p
        ),
      )}
    </p>
  );
}

const STEP_ICON: Record<StepState, ReactNode> = {
  pending: null,
  running: <SpinnerClassic size={12} />,
  done: <Check size={12} strokeWidth={3} />,
  failed: <X size={12} strokeWidth={3} />,
  skipped: <Minus size={12} strokeWidth={3} />,
};
const STEP_RING: Record<StepState, string> = {
  pending: "bg-surface-2 text-fg-faint shadow-[0_0_0_1px_var(--color-line)]",
  running: "bg-building/18 text-building shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-building)_45%,transparent)]",
  done: "bg-live text-bg",
  failed: "bg-crashed text-on-accent",
  skipped: "bg-surface-3 text-fg-subtle",
};

/** The restore's steps, top to bottom; each badge springs into its new state and the rail fills as steps finish. labels: the list's name and its steps' for other runs. */
export function Stepper({ steps, labels }: { labels?: { list: string; steps: Record<string, ReactNode> }; steps: { name: string; state: StepState; message?: string; startedAt?: string | null; finishedAt?: string | null }[] }) {
  const spring = useSpring("bouncy");
  const snappy = useSpring("snappy");
  return (
    <ol className="flex flex-col" aria-label={labels?.list ?? "Restore steps"}>
      {steps.map((s, i) => {
        const last = i === steps.length - 1;
        const took = s.startedAt && s.finishedAt ? Date.parse(s.finishedAt) - Date.parse(s.startedAt) : null;
        return (
          <li key={s.name} className="relative flex gap-3" aria-current={s.state === "running" ? "step" : undefined}>
            {!last && (
              <span className="absolute top-6 bottom-0 left-[11px] w-0.5 overflow-hidden rounded-full bg-line" aria-hidden>
                <motion.span className="block h-full w-full origin-top bg-live" initial={false} animate={{ scaleY: s.state === "done" || s.state === "skipped" ? 1 : 0 }} transition={snappy} />
              </span>
            )}
            <span className={cn("relative z-10 grid size-6 shrink-0 place-items-center rounded-full transition-[background-color,color,box-shadow] duration-200", STEP_RING[s.state])}>
              <AnimatePresence mode="popLayout" initial={false}>
                <motion.span key={s.state} initial={{ scale: 0.5, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.5, opacity: 0 }} transition={spring} className="grid place-items-center">
                  {STEP_ICON[s.state] ?? <span className="text-[10px] font-medium tabular">{i + 1}</span>}
                </motion.span>
              </AnimatePresence>
            </span>
            <div className={cn("min-w-0 flex-1 pt-0.5", !last && "pb-4")}>
              <div className="flex items-baseline justify-between gap-2">
                <span className={cn("text-[13px]", s.state === "pending" ? "text-fg-subtle" : "text-fg", s.state === "failed" && "text-crashed")}>{labels?.steps[s.name] ?? STEP_LABEL[s.name] ?? s.name}</span>
                <span className="h-4 font-mono text-2xs text-fg-subtle tabular">{took !== null ? duration(took) : s.state === "running" ? "…" : ""}</span>
              </div>
              {/* The message line is reserved so steps never jump when one arrives. */}
              <Truncated as="p" className="h-4 text-2xs text-fg-subtle">{s.message ?? ""}</Truncated>
            </div>
          </li>
        );
      })}
    </ol>
  );
}
