// The Cron tab of a scheduled service: the schedule in words with Run now,
// the next firings counting down, and the run history (status, trigger,
// duration, exit code, the output tail on expand). A running row ticks its
// elapsed time and can be stopped. Live through cron.run events (queries.ts).
// Patterns: run list with trigger source and duration (Databricks job runs),
// a row action menu with Run now (Cloudera job log), Run now as a manual job
// outside the overlap policy (kubectl create job --from=cronjob).
import { CalendarClock, ChevronRight, CircleAlert, CircleCheck, CircleSlash, CircleX, Copy, FileText, Hand, Play, RotateCw, Square, Timer } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import type { Resource } from "@/api/types";
import { explainCron } from "@/forms/cron";
import { cn } from "@/lib/cn";
import { ago, duration } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy, errorText } from "@/panel/ops";
import { openDeployment } from "@/panel/panel-store";
import { cannotRunCron, scheduleOf } from "@/panel/runtime/logic";
import { runCronNow, stopCronRun } from "@/panel/runtime/ops";
import type { CronRun, CronRunStatus, CronView } from "@/panel/runtime/api";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import { dropPast, isRunning, runDuration, runSummary, statusLabel, statusTone, until } from "./logic";
import { useCron, useCronLive } from "./queries";
import { CronMonitorSection } from "@/cronmon/CronMonitorSection";

const utc = new Intl.DateTimeFormat(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone: "UTC" });
const local = new Intl.DateTimeFormat(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });

const overlapText: Record<CronView["overlap"], string> = {
  skip: "Skips a firing while a run is still going",
  allow: "Runs can overlap",
  replace: "A new firing stops the run still going",
};

/** Now, refreshed every ui.panel.elapsed_tick while `active`. */
function useNow(active = true): number {
  const tick = useSetting("ui.panel.elapsed_tick");
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (!active) return;
    const t = setInterval(() => setNow(Date.now()), tick);
    return () => clearInterval(t);
  }, [active, tick]);
  return now;
}

export function CronTab({ envId, resource }: { envId: string; resource: Resource }) {
  const deployed = !!resource.status;
  const { data, isPending, error, refetch } = useCron(resource.id, deployed);
  useCronLive(envId, resource.id);
  const schedule = scheduleOf(resource);

  if (!schedule)
    return <EmptyState icon={CalendarClock} title="Not a cron job" body="Set a schedule in Settings › Schedule and this service runs on it instead of always on. Its runs show here." />;
  if (!deployed)
    return (
      <div className="flex flex-col gap-4">
        <ScheduleCard envId={envId} resource={resource} view={undefined} />
        <EmptyState icon={CalendarClock} title="Not deployed yet" body="Deploy your staged changes and it starts running on this schedule. Every run shows here with its output." />
      </div>
    );
  if (isPending)
    return (
      <div className="flex flex-col gap-3">
        <Skeleton className="h-[104px] rounded-[14px]" />
        {[0, 1, 2].map((i) => (
          <Skeleton key={i} className="h-[52px] rounded-[12px]" />
        ))}
      </div>
    );
  if (error)
    return (
      <EmptyState
        icon={CalendarClock}
        title="Couldn't load the cron runs"
        body={errorText(error)}
        action={
          <Button size="sm" icon={RotateCw} onClick={() => refetch()}>
            Try again
          </Button>
        }
      />
    );

  return (
    <div className="flex flex-col gap-4">
      <ScheduleCard envId={envId} resource={resource} view={data} />
      <CronMonitorSection envId={envId} resource={resource} /> {/* P2b cron monitoring (src/cronmon) */}
      <NextRuns view={data} />
      <History envId={envId} resource={resource} view={data} />
    </div>
  );
}

function Chip({ children, title }: { children: ReactNode; title?: string }) {
  return (
    <span title={title} className="inline-flex h-5 items-center rounded-full bg-tint/[0.05] px-2 font-mono text-[10px] text-fg-muted">
      {children}
    </span>
  );
}

function ScheduleCard({ envId, resource, view }: { envId: string; resource: Resource; view: CronView | undefined }) {
  const schedule = view?.schedule || scheduleOf(resource);
  const e = explainCron(schedule);
  const why = cannotRunCron(resource);
  return (
    <section className="rounded-[14px] bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]" aria-label="Schedule">
      <div className="flex items-start gap-3">
        <span className="grid size-9 shrink-0 place-items-center rounded-md bg-building/12 text-building">
          <CalendarClock size={18} strokeWidth={1.8} aria-hidden />
        </span>
        <div className="min-w-0 flex-1">
          <div className="truncate font-display text-[17px] leading-6 text-fg">{e.ok ? e.text.replace(/ UTC$/, "") : "Invalid schedule"}</div>
          <div className="mt-1 flex flex-wrap items-center gap-1">
            <Chip title="The cron expression (minute hour day month weekday)">{schedule}</Chip>
            <Chip title="Cron schedules run in UTC">UTC</Chip>
            {view && <Chip title={overlapText[view.overlap]}>overlap: {view.overlap}</Chip>}
            {view && view.timeoutMs > 0 && <Chip title="A run is stopped after this long (Settings › Schedule › timeout)">timeout {duration(view.timeoutMs)}</Chip>}
          </div>
        </div>
        <Button size="sm" variant="primary" icon={Play} disabled={!!why} onClick={() => runCronNow(envId, resource.id)}>
          Run now
        </Button>
      </div>
      {!e.ok && <p className="mt-2 text-xs text-danger">{e.text}. Fix it in Settings › Schedule.</p>}
      {why && e.ok && <p className="mt-2 text-xs text-fg-subtle">{why}.</p>}
    </section>
  );
}

function NextRuns({ view }: { view: CronView }) {
  const now = useNow();
  const next = dropPast(view.nextRuns, now);
  if (!next.length) return null;
  return (
    <section aria-label="Next runs">
      <h3 className="mb-1.5 px-1 text-2xs font-medium text-fg-subtle">Next runs</h3>
      <ol className="flex flex-col">
        {next.map((t, i) => (
          <li key={t} className="flex h-6 items-center gap-2 px-1 text-xs">
            <span className={cn("size-1.5 rounded-full", i === 0 ? "bg-live" : "bg-fg-faint")} aria-hidden />
            <span className="font-mono text-[11px] text-fg-muted tabular" title={new Date(t).toString()}>
              {utc.format(new Date(t))} UTC
            </span>
            <span className={cn("ml-auto tabular", i === 0 ? "text-fg" : "text-fg-subtle")}>{until(Date.parse(t) - now)}</span>
          </li>
        ))}
      </ol>
    </section>
  );
}

function History({ envId, resource, view }: { envId: string; resource: Resource; view: CronView }) {
  const limit = useSetting("ui.panel.history_limit");
  const [showAll, setShowAll] = useState(false);
  const now = useNow(!view.runs.length);
  const runs = view.runs;
  const shown = showAll ? runs : runs.filter((r, i) => i < limit || isRunning(r));
  if (!runs.length) {
    const first = view.nextRuns[0];
    return (
      <EmptyState
        icon={Timer}
        title="No runs yet"
        body={first ? `The first one runs ${utc.format(new Date(first))} UTC (${until(Date.parse(first) - now)}). Run it now to try it.` : "Run it now to try it. Each run shows here with its exit code and output."}
      />
    );
  }
  return (
    <section aria-label="Runs">
      <h3 className="mb-1.5 flex items-center gap-1.5 px-1 text-2xs font-medium text-fg-subtle">
        Runs <span className="tabular">{runs.length}</span>
      </h3>
      <ul className="flex flex-col gap-2">
        <AnimatePresence initial={false}>
          {shown.map((r) => (
            <RunRow key={r.id} envId={envId} resource={resource} run={r} />
          ))}
        </AnimatePresence>
      </ul>
      {runs.length > shown.length && (
        <Button size="sm" variant="ghost" className="mt-2 w-full" onClick={() => setShowAll(true)}>
          Show {runs.length - shown.length} more
        </Button>
      )}
    </section>
  );
}

const icons: Record<Exclude<CronRunStatus, "running">, typeof CircleCheck> = {
  succeeded: CircleCheck,
  failed: CircleX,
  timed_out: Timer,
  skipped: CircleSlash,
  missed: CircleAlert,
};

function StatusIcon({ status }: { status: CronRunStatus }) {
  const bouncy = useSpring("bouncy");
  const Icon = status === "running" ? null : icons[status];
  return (
    <span className={cn("grid size-5 shrink-0 place-items-center", toneText[statusTone[status]])}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span key={status} className="grid place-items-center" initial={{ scale: 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.4, opacity: 0 }} transition={bouncy}>
          {Icon ? <Icon size={15} strokeWidth={2} aria-label={statusLabel[status]} /> : <SpinnerClassic size={14} />}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

function RunRow({ envId, resource, run }: { envId: string; resource: Resource; run: CronRun }) {
  const running = isRunning(run);
  const now = useNow(running);
  const [open, setOpen] = useState(false);
  const spring = useSpring("bouncy");
  const fold = useSpring("snappy");
  const reduce = useReduce();
  const took = runDuration(run, now);
  const at = run.startedAt ?? run.scheduledAt;
  const output = run.output?.join("\n") ?? "";
  const expandable = !running && (!!output || !!run.message);
  const logs = () => run.deploymentId && openDeployment(resource.id, run.deploymentId, "runtime");
  const menu = useContextMenu(() => [
    { kind: "item", label: expandable ? (open ? "Hide output" : "Show output") : "No output kept", icon: FileText, disabled: expandable ? false : "This run kept no output", onSelect: () => setOpen((o) => !o) },
    { kind: "item", label: "Runtime logs", icon: FileText, disabled: run.deploymentId ? false : "No deployment recorded", onSelect: logs },
    { kind: "separator" },
    { kind: "item", label: "Copy output", icon: Copy, disabled: output ? false : "This run kept no output", onSelect: () => void copy(output, "output") },
    { kind: "item", label: "Copy run id", icon: Copy, onSelect: () => void copy(run.id, "run id") },
    { kind: "separator" },
    { kind: "item", label: "Run again now", icon: Play, disabled: cannotRunCron(resource), onSelect: () => void runCronNow(envId, resource.id) },
    { kind: "item", label: "Stop run…", icon: Square, danger: true, disabled: running ? false : "Not running", onSelect: () => void stopCronRun(envId, resource.id, run) },
  ]);

  return (
    <motion.li
      layout="position"
      initial={{ opacity: 0, y: reduce ? 0 : -8, scale: reduce ? 1 : 0.97 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, scale: 0.97, transition: { duration: 0.15 } }}
      transition={spring}
      onContextMenu={menu}
      className={cn(
        "overflow-hidden rounded-[12px] bg-[color-mix(in_oklab,var(--color-bg),var(--color-canvas)_50%)] shadow-[0_0_0_1px_var(--color-line)] transition-[box-shadow] duration-300 ease-out",
        running && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-building)_55%,transparent),inset_0_-12px_20px_-16px_color-mix(in_oklab,var(--color-building)_60%,transparent)]",
      )}
    >
      <div className="flex min-h-[52px] items-center gap-2.5 px-3 py-2">
        <StatusIcon status={run.status} />
        <button
          type="button"
          disabled={!expandable}
          aria-expanded={expandable ? open : undefined}
          onClick={() => setOpen((o) => !o)}
          className="flex min-w-0 flex-1 cursor-default flex-col items-start text-left outline-none k-ring rounded-xs"
        >
          <span className="flex w-full min-w-0 items-center gap-1.5 text-[13px] leading-5 text-fg">
            <span className={cn("shrink-0", toneText[statusTone[run.status]])}>{statusLabel[run.status]}</span>
            <span className="truncate text-fg-subtle" title={local.format(new Date(at))}>
              · {ago(at, now)}
            </span>
            {run.trigger === "manual" && (
              <span className="inline-flex h-4 shrink-0 items-center gap-0.5 rounded-full bg-accent/12 px-1.5 text-[10px] font-medium text-accent" title="Started with Run now, outside the schedule">
                <Hand size={9} aria-hidden />
                manual
              </span>
            )}
          </span>
          <span className="w-full truncate font-mono text-[11px] leading-4 text-fg-subtle">{running ? `Started ${local.format(new Date(at))}` : runSummary(run)}</span>
        </button>
        <span className="flex shrink-0 items-center gap-1.5">
          {run.exitCode != null && !running && (
            <span className={cn("inline-flex h-5 items-center rounded-full px-1.5 font-mono text-[10px]", run.exitCode === 0 ? "bg-live/10 text-live" : "bg-crashed/12 text-crashed")} title="Exit code">
              exit {run.exitCode}
            </span>
          )}
          {took !== undefined && <span className={cn("w-[52px] text-right font-mono text-[11px] tabular", running ? "text-building" : "text-fg-muted")}>{duration(took)}</span>}
          {running ? (
            <Button size="xs" variant="ghost" icon={Square} className="hover:not-disabled:text-danger" onClick={() => stopCronRun(envId, resource.id, run)}>
              Stop
            </Button>
          ) : (
            <ChevronRight size={14} aria-hidden className={cn("text-fg-subtle transition-[rotate,opacity] duration-200 ease-out", open && "rotate-90", !expandable && "opacity-0")} />
          )}
        </span>
      </div>
      <AnimatePresence initial={false}>
        {open && expandable && (
          <motion.div key="out" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={fold} className="overflow-hidden">
            <div className="relative mx-3 mb-3 rounded-xs bg-bg/70 shadow-[inset_0_0_0_1px_var(--color-line)]">
              {output ? (
                <>
                  <pre className="max-h-56 overflow-auto p-2.5 pr-9 font-mono text-[11px] leading-[17px] whitespace-pre-wrap text-fg-muted">{output}</pre>
                  <CopyButton text={output} what="output" className="absolute top-1 right-1" />
                </>
              ) : (
                <p className="p-2.5 text-xs text-fg-muted">{run.message}</p>
              )}
              {run.deploymentId && (
                <button type="button" onClick={logs} className="mx-2.5 mb-2 text-2xs text-accent hover:underline k-ring rounded-xs">
                  Full output in the runtime logs
                </button>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.li>
  );
}
