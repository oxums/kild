// The rollout bar on a deployment's page (D196): steps, the live split as two
// spring-animated halves, analysis chips (new against old for each metric) and
// the release actions. Blue-green shows the preview header chip, Switch
// traffic, and Switch back with the time left before the old version stops.
// Every number sits in a fixed-width tabular slot, so nothing shifts as it ticks.
import { Check, FlaskConical, GitBranch, Split } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { Button } from "@/ui/button";
import { Hold } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { allowed, pct, remainingAt, running, serverNow, type AnalysisRun, type MetricResult, type Rollout } from "./api";
import { RELEASE_ACTIONS, runRelease } from "./actions";
import { useRolloutsQuery } from "./live";

/** The bar for a deployment that is either side of a release. */
export function RolloutBar({ envId, deploymentId }: { envId: string; deploymentId: string }) {
  const q = useRolloutsQuery(envId);
  const r = q.data?.find((x) => x.id === deploymentId || x.stable === deploymentId);
  const spring = useSpring("snappy");
  if (q.isPending) return <Hold />;
  return (
    <AnimatePresence initial={false}>
      {r && (
        <motion.div key="rollout" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
          <div className="pt-2 pb-1">
            <Card r={r} viewingOld={r.stable === deploymentId} />
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** Server time, ticking each second while something counts down. */
function useServerNow(on: boolean) {
  const [now, setNow] = useState(serverNow);
  useEffect(() => {
    if (!on) return;
    const t = setInterval(() => setNow(serverNow()), 1000);
    return () => clearInterval(t);
  }, [on]);
  return now;
}

const STATE: Record<Rollout["state"], { label: string; tone: string }> = {
  progressing: { label: "Progressing", tone: "text-building" },
  waiting: { label: "Waiting for approval", tone: "text-warning" },
  paused: { label: "Paused", tone: "text-warning" },
  promoting: { label: "Promoting", tone: "text-building" },
  aborting: { label: "Aborting", tone: "text-crashed" },
  done: { label: "Done", tone: "text-live" },
  aborted: { label: "Aborted", tone: "text-crashed" },
};

/** Blue-green after the switch: when the old version stops (switch back is possible until then). */
export function keepLeft(r: Rollout, now: number): number {
  if (r.strategy !== "blue-green" || !r.switchedAt || !r.keepSeconds) return 0;
  return Math.max(Date.parse(r.switchedAt) + r.keepSeconds * 1000 - now, 0);
}

function Card({ r, viewingOld }: { r: Rollout; viewingOld: boolean }) {
  const now = useServerNow(running(r) || !!r.switchedAt);
  const left = remainingAt(r, now);
  const deadline = r.state === "waiting" && r.deadline ? Math.max(Date.parse(r.deadline) - now, 0) : 0;
  const keep = keepLeft(r, now);
  const can = allowed(r);
  const st = STATE[r.state];
  const canary = r.strategy === "canary";
  const lastRun: AnalysisRun | undefined = r.runs?.at(-1);
  return (
    <section aria-label={`${canary ? "Canary" : "Blue-green"} release`} className={cn("rounded-lg border bg-surface px-3 py-2.5 shadow-[0_1px_2px_var(--color-shadow)]", r.state === "aborted" || r.error ? "border-crashed/40" : "border-line")}>
      <header className="flex h-5 min-w-0 items-center gap-2 text-[13px]">
        {canary ? <FlaskConical size={14} aria-hidden className={st.tone} /> : <GitBranch size={14} aria-hidden className={st.tone} />}
        <span className="shrink-0 font-medium text-fg">{canary ? "Canary release" : "Blue-green release"}</span>
        <span aria-live="polite" className={cn("shrink-0 text-xs font-medium", st.tone)}>
          {st.label}
        </span>
        {viewingOld && <span className="shrink-0 text-2xs text-fg-subtle">this is the old version</span>}
        <span className="flex-1" />
        <span className="shrink-0 font-mono text-xs text-fg-muted tabular">
          {left > 0 ? `${duration(left)} left in step` : deadline > 0 ? `${r.onFailure === "pause" ? "pauses" : "aborts"} in ${duration(deadline)}` : keep > 0 ? `old version stops in ${duration(keep)}` : ""}
        </span>
      </header>
      <p className="mt-1 min-h-4 truncate text-xs text-fg-muted" title={r.message}>
        {r.message}
      </p>
      <SplitBar r={r} />
      {canary && <Steps r={r} />}
      {r.error && <p className="mt-1.5 text-xs leading-5 break-words text-crashed select-text">{r.error}</p>}
      {lastRun && <Analysis run={lastRun} />}
      <footer className="mt-2 flex min-w-0 flex-wrap items-center gap-1.5">
        {!canary && r.header && r.step === 0 && running(r) && <PreviewChip name={r.header.name} value={r.header.value} />}
        <span className="flex-1" />
        {RELEASE_ACTIONS.filter((s) => can.has(s.action)).map((s) => (
          <Button key={s.action} size="xs" variant={s.action === "abort" || s.action === "switch-back" ? "ghost" : s.action === "promote" || s.action === "switch" ? "primary" : "secondary"} icon={s.icon} onClick={() => runRelease(r, s.action)}>
            {s.action === "switch-back" && keep > 0 ? `Switch back (${duration(keep)})` : s.title.replace(" release", "")}
          </Button>
        ))}
      </footer>
    </section>
  );
}

/** Old and new side by side; the new half grows with a spring as routers confirm each share. */
function SplitBar({ r }: { r: Rollout }) {
  const spring = useSpring("bouncy");
  const w = r.weight / 1000;
  const applying = r.target !== r.weight;
  return (
    <div className="mt-2">
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated two-part bar; <meter> can't be drawn this way */}
      <div role="meter" aria-label="Share of new requests on the new version" aria-valuemin={0} aria-valuemax={100} aria-valuenow={r.weight / 10} className="relative h-2 overflow-hidden rounded-full bg-tint/[0.1]">
        <motion.span aria-hidden className="absolute inset-0 origin-left rounded-full bg-live" initial={false} animate={{ scaleX: w }} transition={spring} />
        {applying && <motion.span aria-hidden className="absolute inset-y-0 w-px bg-fg/60" initial={false} animate={{ left: `${r.target / 10}%` }} transition={spring} />}
      </div>
      <div className="mt-1 flex h-4 items-center font-mono text-2xs text-fg-subtle tabular">
        <span>
          <span className="text-live">new {pct(r.weight)}</span>
          {applying && <span> → {pct(r.target)}</span>}
        </span>
        <span className="flex-1" />
        <span>old {pct(1000 - r.weight)}</span>
      </div>
    </div>
  );
}

function Steps({ r }: { r: Rollout }) {
  const spring = useSpring("snappy");
  return (
    <ol aria-label="Steps" className="mt-1.5 flex flex-wrap items-center gap-1">
      {r.steps.map((s, i) => {
        const done = i < r.step || r.state === "done";
        const now = i === r.step && running(r);
        return (
          <li key={i}>
            <Tip content={s.approval ? "Until someone promotes it" : `For ${duration((s.duration ?? 0) * 1000)}`}>
              <span className={cn("relative inline-flex h-5 items-center gap-1 rounded-full px-2 font-mono text-2xs tabular", done ? "text-live" : now ? "text-fg" : "text-fg-subtle")}>
                {now && <motion.span layoutId={`step-${r.id}`} transition={spring} aria-hidden className="absolute inset-0 rounded-full bg-tint/[0.08] shadow-[0_0_0_1px_var(--color-line)]" />}
                {done && <Check size={10} aria-hidden className="relative" />}
                <span className="relative">{s.weight}%</span>
                {s.approval && <span className="relative font-sans">· approval</span>}
              </span>
            </Tip>
          </li>
        );
      })}
    </ol>
  );
}

const METRIC: Record<string, string> = { error_rate: "Errors", latency: "Latency", restarts: "Restarts", query: "Query" };
const fmt = (m: MetricResult, v: number) => (m.metric === "error_rate" ? `${Math.round(v * 100) / 100}%` : m.metric === "latency" ? `${Math.round(v)} ms` : String(Math.round(v * 100) / 100));

function Analysis({ run }: { run: AnalysisRun }) {
  return (
    <ul aria-label="Analysis" className="mt-2 flex flex-wrap gap-1.5">
      {run.results.map((m) => (
        <li key={m.metric}>
          <Tip content={m.why || `New ${fmt(m, m.canary)}, old ${fmt(m, m.stable)}, limit ${fmt(m, m.limit)}`}>
            <span className={cn("inline-flex h-6 items-center gap-1.5 rounded-full px-2 text-2xs shadow-[0_0_0_1px_var(--color-line)]", m.verdict === "fail" && "bg-crashed/10")}>
              <span className="font-medium text-fg">{METRIC[m.metric] ?? m.metric}</span>
              <span className="font-mono text-fg-muted tabular">
                {fmt(m, m.canary)} / {fmt(m, m.stable)}
              </span>
              <span className={cn("font-medium", m.verdict === "pass" ? "text-live" : m.verdict === "fail" ? "text-crashed" : "text-warning")}>
                {m.verdict === "pass" ? "pass" : m.verdict === "fail" ? "fail" : "not enough traffic"}
              </span>
            </span>
          </Tip>
        </li>
      ))}
    </ul>
  );
}

/** The private preview: requests with this header reach the new version before the switch (D221). */
function PreviewChip({ name, value }: { name: string; value: string }) {
  return (
    <span className="inline-flex h-6 min-w-0 items-center gap-1 rounded-full bg-tint/[0.05] pr-0.5 pl-2 text-2xs text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
      <Split size={11} aria-hidden />
      <span className="shrink-0">Preview</span>
      <span className="min-w-0 truncate font-mono" title={`${name}: ${value}`}>
        {name}: {value}
      </span>
      <CopyButton text={`${name}: ${value}`} what="the preview header" />
    </span>
  );
}
