// Pieces of the Instances page: the state with its dot, the bar of the last
// day, the run of updates, and what the confirm dialogs show.
import { Check, CircleDashed, Minus, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { StateDot } from "@/nodes/parts";
import { CommandLine } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { SpinnerClassic } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import { Tip, Truncated } from "@/ui/tooltip";
import type { Peer } from "./api";
import { DAY, dayText, segments, time, updateSummary, type CardText, type StepState, type UpdateStep } from "./logic";
import { clearRun, useRun } from "./update-store";

export function State({ s }: { s: CardText }) {
  return (
    <span className="inline-flex min-w-0 items-center gap-1.5 text-xs">
      <StateDot tone={s.tone} />
      <Truncated className={cn("tabular font-medium", toneText[s.tone])}>{s.word}</Truncated>
    </span>
  );
}

/** When it answered this server in the last 24 hours. Holds its height while nobody watches. */
export function DayBar({ peer, now }: { peer: Peer; now: number }) {
  const segs = segments(peer, now);
  const text = peer.watch ? dayText(segs) : "Not watched from here";
  return (
    <Tip content={peer.watch ? text : "Turn on Watch from here to be told when it is silent"}>
      <div role="img" aria-label={`The last 24 hours. ${text}`} className="flex h-1.5 w-full gap-px overflow-hidden rounded-full bg-tint/[0.07]">
        {peer.watch &&
          segs.map((s) => (
            <span
              key={s.from}
              title={s.up === false ? `Silent from ${time(new Date(s.from).toISOString(), now)} to ${time(new Date(s.to).toISOString(), now)}` : undefined}
              style={{ flexGrow: (s.to - s.from) / DAY, flexBasis: s.up === false ? 3 : 0 }}
              className={cn("h-full", s.up === undefined ? "bg-transparent" : s.up ? "bg-live/70" : "bg-danger")}
            />
          ))}
      </div>
    </Tip>
  );
}

export function UpdateOrder({ rows, self }: { rows: { name: string; from: string; to?: string }[]; self: boolean }) {
  return (
    <div className="flex flex-col gap-2">
      <ol className="flex max-h-60 flex-col gap-1 overflow-y-auto">
        {rows.map((r, i) => (
          <li key={i} className="flex items-baseline gap-2 text-xs">
            <span className="tabular w-4 shrink-0 text-right text-fg-subtle">{i + 1}</span>
            <Truncated className="min-w-0 flex-1 text-fg">{r.name}</Truncated>
            <span className="shrink-0 font-mono text-2xs text-fg-subtle">
              {r.from} to {r.to ?? "the newest"}
            </span>
          </li>
        ))}
      </ol>
      <p className="text-xs text-pretty text-fg-muted">
        {rows.length > 1 ? "One after the other: the next starts when the last answers with the new version, and the first that does not stops it. " : ""}
        Each restarts for a few seconds; what runs on it keeps running.{self && " This one goes last, and this page reconnects by itself."} Keep this tab open.
      </p>
    </div>
  );
}

const WORD: Record<StepState, string> = { waiting: "Waiting", updating: "Updating", done: "Updated", current: "Was up to date", failed: "Not updated", skipped: "Not started" };

function StepIcon({ state }: { state: StepState }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <span className="relative grid size-4 shrink-0 place-items-center">
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span key={state} initial={{ opacity: 0, scale: reduce ? 1 : 0.5 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.5 }} transition={spring} className="grid place-items-center">
          {state === "updating" ? (
            <SpinnerClassic size={14} className="text-building" />
          ) : state === "done" || state === "current" ? (
            <Check size={14} className={state === "done" ? "text-live" : "text-fg-subtle"} />
          ) : state === "failed" ? (
            <X size={14} className="text-danger" />
          ) : state === "skipped" ? (
            <Minus size={14} className="text-fg-subtle" />
          ) : (
            <CircleDashed size={14} className="text-fg-subtle" />
          )}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

function Step({ s }: { s: UpdateStep }) {
  return (
    <li className="flex h-6 items-center gap-2 text-xs">
      <StepIcon state={s.state} />
      <Truncated className="min-w-0 flex-1 text-fg">{s.name}</Truncated>
      {s.to && s.from !== s.to && <span className="shrink-0 font-mono text-2xs text-fg-subtle">{`${s.from} to ${s.to}`}</span>}
      <span className={cn("w-24 shrink-0 text-right", s.state === "failed" ? "text-danger" : "text-fg-muted")}>{WORD[s.state]}</span>
    </li>
  );
}

/** The run, above the cards: whose turn it is, and what to do where it stopped. */
export function RunPanel() {
  const run = useRun();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const end = run && !run.running ? updateSummary(run.steps) : undefined;
  return (
    <AnimatePresence initial={false}>
      {run && (
        <motion.section
          key="run"
          aria-label="Updates"
          initial={{ opacity: 0, height: 0, scale: reduce ? 1 : 0.98 }}
          animate={{ opacity: 1, height: "auto", scale: 1 }}
          exit={{ opacity: 0, height: 0, scale: reduce ? 1 : 0.98 }}
          transition={spring}
          className="overflow-hidden"
        >
          <div className="mb-3 rounded-lg bg-surface p-4 shadow-[inset_0_0_0_1px_var(--color-line)]">
            <div className="mb-2 flex h-7 items-center justify-between gap-3">
              <h2 aria-live="polite" className="text-[13px] font-medium text-fg">
                {end ? end.title : `Updating ${run.steps.find((s) => s.state === "updating")?.name ?? ""}`}
              </h2>
              {end ? (
                <Button size="xs" variant="ghost" onClick={() => void clearRun()}>
                  Dismiss
                </Button>
              ) : (
                <span className="text-2xs text-fg-subtle">Keep this tab open</span>
              )}
            </div>
            <ol className="flex flex-col">
              {run.steps.map((s) => (
                <Step key={s.id} s={s} />
              ))}
            </ol>
            {end?.command && (
              <div className="mt-2 flex flex-col gap-2">
                <p className="text-xs text-pretty text-fg-muted select-text">
                  <SettingText text={end.detail} />
                </p>
                <CommandLine command={end.command} />
              </div>
            )}
          </div>
        </motion.section>
      )}
    </AnimatePresence>
  );
}
