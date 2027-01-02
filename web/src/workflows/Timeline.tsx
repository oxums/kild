// A run from top to bottom: one row per step, each with a bar on one shared
// time axis, so what took long and what ran side by side is seen at a glance.
//
// Research: bars on a time axis are read as exactly as other timelines and
// faster (93 people, IEEE VIS 2024, https://aa.ieeevis.org/year/2024/program/paper_v-tvcg-20243358919.html).
// To scale alone, hours of waiting press everything else into one block
// (https://community.temporal.io/t/feature-request-interactive-zoom-for-the-event-history-timeline/18315),
// which is why Temporal has a second view without the clock. Here idle
// stretches are drawn short and marked instead (logic.ts, scaleOf). Waiting for
// a turn is a pale piece before the bar, as in Inngest's traces
// (https://www.inngest.com/docs/platform/monitor/traces.md).
//
// Nothing jumps: a row has one height, new steps only join at the end, a step
// opens only when somebody opens it, and the axis grows in round steps.
import { ChevronRight, CornerDownRight, ScrollText, Undo2, Waypoints } from "lucide-react";
import { motion } from "motion/react";
import { memo, useRef, useState, type CSSProperties, type KeyboardEvent, type ReactNode } from "react";
import { JsonTree } from "@/data/JsonTree";
import { Problem } from "@/data/parts";
import { Fold, Printed } from "@/issues/Trace";
import { CopyButton } from "@/panel/CopyButton";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Chip } from "@/team/parts";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { alike, axisOf, barsOf, brief, cutsMask, errorLine, focusStep, isOver, left, oneLine, span, startedBy, stepName, stepSays, type Bar, type Scale } from "./logic";
import { stepMenu, type FlowUi } from "./menus";
import * as ops from "./ops";
import { StatusGlyph, StepGlyph } from "./parts";
import { useStep } from "./queries";
import type { RunStatus, WorkflowError, WorkflowRunView, WorkflowStep } from "./types";
import "./workflows.css";

const TONE: Record<Bar["tone"], string> = {
  done: "bg-live",
  failed: "bg-crashed",
  busy: "bg-building",
  idle: "bg-tint/20",
  rest: "bg-warning/25",
  plan: "k-plan",
  queue: "bg-tint/10",
};
const GRID = "grid grid-cols-[14px_minmax(0,1fr)_auto] items-center gap-x-2 @lg:grid-cols-[14px_minmax(0,13rem)_minmax(0,1fr)_6.5rem]";

export function Timeline({ r, now, ui }: { r: WorkflowRunView; now: number; ui: FlowUi }) {
  const idle = useSetting("ui.workflows.idle_width") / 100;
  const scale = axisOf(r, now, idle);
  const over = isOver(r);
  const at = focusStep(r);
  // What failed is why somebody looks: it is open from the start, and nothing else opens by itself.
  const [open, setOpen] = useState<ReadonlySet<number>>(() => new Set(r.status === "failed" && at ? [at] : []));
  const toggle = (k: number) =>
    setOpen((s) => {
      const n = new Set(s);
      if (!n.delete(k)) n.add(k);
      return n;
    });
  const box = useRef<HTMLDivElement>(null);
  const row = (k: number) => box.current?.querySelector<HTMLElement>(`[data-step="${k}"]`);
  const reduce = useReduce();
  const jump = (k: number) => {
    row(k)?.focus({ preventScroll: true });
    row(k)?.scrollIntoView({ block: "center", behavior: reduce ? "auto" : "smooth" });
  };
  const onKey = (e: KeyboardEvent) => {
    const d = e.key === "ArrowDown" || e.key === "j" ? 1 : e.key === "ArrowUp" || e.key === "k" ? -1 : 0;
    const from = (e.target as HTMLElement).closest<HTMLElement>("[data-step]");
    if (!d || !from) return;
    e.preventDefault();
    const all = [...box.current!.querySelectorAll<HTMLElement>("[data-step]")];
    all[all.indexOf(from) + d]?.focus();
  };
  const total = Date.parse(r.endedAt ?? new Date(now).toISOString()) - Date.parse(r.startedAt ?? r.createdAt);
  const undone = new Map(r.timeline.filter((s) => s.undoes).map((s) => [s.undoes!, s.state]));
  const far = r.timeline.length > 12 && at;
  return (
    <section aria-label="Steps" className="flex flex-col gap-1.5">
      <div className="flex h-6 items-center gap-2">
        <h3 className="text-xs font-medium text-fg-muted">Steps</h3>
        <span className="tabular text-2xs text-fg-subtle">
          {r.stepsDone} of {r.steps}
        </span>
        {far && (
          <Button size="xs" variant="ghost" className="ml-auto" onClick={() => jump(at)}>
            {r.status === "failed" ? "Go to the failed step" : "Go to the newest step"}
          </Button>
        )}
      </div>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- arrow keys between the rows, which are buttons */}
      <div ref={box} onKeyDown={onKey} className="@container overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]" style={{ "--k-cuts": cutsMask(scale.cuts) } as CSSProperties}>
        <Axis scale={scale} total={total} running={!over} />
        <ol>
          <Ends r={r} k={0} name="Start" says={startedBy(r)} size={r.inputSize} what="input" value={r.input} open={open.has(0)} onToggle={() => toggle(0)} ui={ui} status={undefined} />
          {r.timeline.map((s) => (
            <Row key={s.position} s={s} r={r} bars={barsOf(s, scale, now, over)} right={besides(s, now, over)} over={over} undone={undone.get(s.position)} open={open.has(s.position)} onToggle={() => toggle(s.position)} jump={jump} ui={ui} />
          ))}
          {/* A failed run already says it at the step. */}
          {over && !(r.status === "failed" && r.error?.step) && <Ends r={r} k={-1} name={r.status === "done" ? "Done" : r.status === "failed" ? "Failed" : "Cancelled"} says={r.status === "done" ? "" : r.error ? errorLine(r.error) : (r.reason ?? "")} size={r.status === "done" ? r.resultSize : 0} what="result" value={r.result} error={r.error} open={open.has(-1)} onToggle={() => toggle(-1)} ui={ui} status={r.status} />}
        </ol>
      </div>
    </section>
  );
}

/** Narrower than this, a stretch has no room for its length or for a pointer. */
const NAMED = 0.055;

/** What stands at the end of a step's row. */
function besides(s: WorkflowStep, now: number, over: boolean) {
  const says = stepSays(s, now, over);
  if (says) return says;
  if (s.busy) return s.startedAt ? left(now - Date.parse(s.startedAt)) : "";
  return s.startedAt && s.endedAt && !s.takenOver ? span(Date.parse(s.endedAt) - Date.parse(s.startedAt)) : "";
}

function Axis({ scale, total, running }: { scale: Scale; total: number; running: boolean }) {
  return (
    <div className={cn(GRID, "h-6 border-b border-line bg-canvas/40 px-2 text-2xs text-fg-subtle @max-lg:hidden")}>
      <span />
      <span />
      <span className="relative h-full overflow-hidden">
        <span className="k-cut absolute inset-0" aria-hidden />
        {scale.cuts.filter((c) => c.to - c.from > NAMED).map((c) => (
          <Tip key={c.from} content={`${span(c.ms)} without work, drawn shorter`}>
            <span className="absolute inset-y-0 grid place-items-center overflow-hidden" style={{ left: `${c.from * 100}%`, width: `${(c.to - c.from) * 100}%` }}>
              <span className="tabular relative rounded-xs bg-surface px-0.5 leading-4 whitespace-nowrap">{brief(c.ms)}</span>
            </span>
          </Tip>
        ))}
      </span>
      <span className="tabular text-right" title={running ? "Since it began" : "From its first step to its end"}>
        {span(total)}
      </span>
    </div>
  );
}

function Bars({ bars }: { bars: Bar[] }) {
  return (
    <span aria-hidden className="relative block h-full overflow-hidden">
      <span className="k-cut absolute inset-0" />
      {bars.map((b, i) => (
        <span
          key={`${i}${b.tone}`}
          className={cn("absolute top-1/2 h-2 min-w-[3px] -translate-y-1/2 rounded-[3px] transition-[left,width,background-color] duration-[calc(320ms*var(--k-dur,1))] ease-out motion-reduce:transition-none", b.tone === "rest" && "h-[3px]", b.tone === "queue" && "h-1", b.tone === "busy" && "k-busy", TONE[b.tone])}
          // The end of the axis is inside the row also for what has no length.
          style={{ left: `min(${b.from * 100}%, calc(100% - 3px))`, width: `${(b.to - b.from) * 100}%` }}
        />
      ))}
    </span>
  );
}

function Chevron({ open }: { open: boolean }) {
  const spring = useSpring("snappy");
  return (
    <motion.span initial={false} animate={{ rotate: open ? 90 : 0 }} transition={spring} className="inline-flex shrink-0 text-fg-subtle">
      <ChevronRight size={12} aria-hidden />
    </motion.span>
  );
}

const rowClass = "w-full cursor-default px-2 text-left text-xs outline-none transition-colors duration-[calc(120ms*var(--k-dur,1))] hover:bg-tint/[0.04] k-ring";

interface RowProps {
  s: WorkflowStep;
  r: WorkflowRunView;
  bars: Bar[];
  right: string;
  over: boolean;
  /** The state of the step that undoes this one. */
  undone?: WorkflowStep["state"];
  open: boolean;
  onToggle(): void;
  jump(position: number): void;
  ui: FlowUi;
}
/** A clock and news of other steps draw a row again only if something in it is different. Of the run it needs only what is named here. */
const sameRow = (a: RowProps, b: RowProps) =>
  a.s === b.s &&
  a.right === b.right &&
  a.over === b.over &&
  a.undone === b.undone &&
  a.open === b.open &&
  (["id", "status", "deploymentId", "traceId", "environmentId", "undo"] as const).every((k) => a.r[k] === b.r[k]) &&
  a.ui.no(a.r.environmentId) === b.ui.no(b.r.environmentId) &&
  a.bars.length === b.bars.length &&
  a.bars.every((x, i) => x.from === b.bars[i]!.from && x.to === b.bars[i]!.to && x.tone === b.bars[i]!.tone);

const Row = memo(function Row({ s, r, bars, right, over, undone, open, onToggle, jump, ui }: RowProps) {
  const name = stepName(s.name);
  const reduce = useReduce();
  const spring = useSpring("bouncy");
  const state = s.busy ? "running" : over && s.state === "open" ? "not finished" : s.state;
  return (
    <motion.li initial={{ opacity: 0, y: reduce ? 0 : 6 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="border-t border-line [contain-intrinsic-size:auto_32px] [content-visibility:auto]">
      <button
        type="button"
        data-step={s.position}
        aria-expanded={open}
        aria-label={`${name}, ${state}${undone === "done" ? ", undone" : ""}${right ? `, ${right}` : ""}${s.attempt ? `, ${s.attempt} failed ${s.attempt === 1 ? "try" : "tries"}` : ""}`}
        onClick={onToggle}
        onContextMenu={(e) => openContextMenu(e, () => stepMenu(r, s, ui, onToggle, open, jump))}
        className={cn(rowClass, GRID, "h-11 @lg:h-8")}
      >
        <StepGlyph s={s} over={over} />
        <span className="flex min-w-0 items-center gap-1.5">
          {s.undoes && <Undo2 size={12} aria-hidden className="shrink-0 text-fg-subtle" />}
          <span className={cn("min-w-0 truncate transition-colors duration-[calc(240ms*var(--k-dur,1))]", s.state === "skipped" || s.takenOver || undone === "done" ? "text-fg-muted" : "text-fg")} title={name}>
            {oneLine(name, 120)}
          </span>
          {undone === "done" && (
            <span className="k-rise inline-flex">
              <Chip>Undone</Chip>
            </span>
          )}
          {s.attempt > 0 && (
            <Tip content={`${s.attempt} of ${s.retries + 1} tries failed`}>
              <span className="inline-flex">
                <Chip tone={s.state === "failed" ? "danger" : "warn"} className="tabular">
                  ×{s.attempt}
                </Chip>
              </span>
            </Tip>
          )}
          <Chevron open={open} />
        </span>
        <span className="h-full @max-lg:order-last @max-lg:col-span-2 @max-lg:col-start-2 @max-lg:h-3">
          <Bars bars={bars} />
        </span>
        <span className="tabular truncate text-right text-2xs text-fg-subtle">{right}</span>
      </button>
      <Fold open={open}>
        <Details s={s} r={r} jump={jump} ui={ui} />
      </Fold>
    </motion.li>
  );
}, sameRow);

const when = (iso: string) => new Date(iso).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });

function Details({ s, r, jump, ui }: { s: WorkflowStep; r: WorkflowRunView; jump(position: number): void; ui: FlowUi }) {
  const say =
    s.kind === "sleep"
      ? s.dueAt && `Until ${when(s.dueAt)}`
      : s.kind === "wait"
        ? `For the event ${s.event}${s.match ? `, match ${s.match}` : ""}${s.dueAt ? `, until ${when(s.dueAt)}` : ""}`
        : s.kind === "send"
          ? `Sends the event ${s.event}`
          : s.workflow
            ? `${s.kind === "call" ? "Runs" : "Starts"} ${s.workflow}`
            : "";
  // It may end with an error that no try had: a result that is too large.
  const last = s.tries.at(-1)?.error;
  return (
    <div className="flex flex-col gap-2 pt-0.5 pr-2 pb-2.5 pl-8">
      <div className="flex min-h-6 flex-wrap items-center gap-x-3 gap-y-1 text-2xs text-fg-subtle">
        {say && <span className="text-fg-muted wrap-anywhere">{say}</span>}
        <span className="tabular" title="When it began">
          {when(s.startedAt ?? s.askedAt)}
        </span>
        <span className="ml-auto flex items-center gap-0.5">
          {s.undoes && (
            <Button size="xs" variant="ghost" icon={Undo2} onClick={() => jump(s.undoes!)}>
              Its step
            </Button>
          )}
          {s.runId && (
            <Button size="xs" variant="ghost" icon={CornerDownRight} onClick={() => ui.open(s.runId!)}>
              Its run
            </Button>
          )}
          {s.startedAt && r.deploymentId && !s.takenOver && (
            <Button size="xs" variant="ghost" icon={ScrollText} onClick={() => ops.showLogs(ui.projectId, r, s)}>
              Logs
            </Button>
          )}
          {r.traceId && s.startedAt && !s.takenOver && (
            <Button size="xs" variant="ghost" icon={Waypoints} onClick={() => ops.showTrace(ui.projectId, r.traceId!)}>
              Trace
            </Button>
          )}
        </span>
      </div>
      {alike(s.tries).map(({ from, tries }) => {
        const n = s.attempt - s.tries.length + from + 1;
        const [a, b] = [tries[0]!, tries.at(-1)!];
        return <Failure key={a.at} head={tries.length > 1 ? `Tries ${n} to ${n + tries.length - 1}, ${when(a.at)} to ${when(b.at)}` : `Try ${n}, ${when(a.at)}, ${span(a.ms)}`} e={b.error} />;
      })}
      {s.error && (!last || last.message !== s.error.message || last.name !== s.error.name) && <Failure e={s.error} />}
      {holds(s.size, s.result) && <Value what="result" size={s.size} value={s.result} projectId={ui.projectId} run={r.id} position={s.position} />}
    </div>
  );
}

function Failure({ head, e }: { head?: string; e: WorkflowError }) {
  return (
    <div className="flex flex-col gap-1">
      {head && <span className="tabular text-2xs text-fg-subtle">{head}</span>}
      <Printed className="max-h-56 text-danger" text={e.stack?.includes(e.message) ? e.stack : [!e.name || e.name === "Error" ? e.message : `${e.name}: ${e.message}`, e.stack].filter(Boolean).join("\n")} />
    </div>
  );
}

/** Whether there is anything to show. null is 4 characters, and says nothing; of what was too large only the size is here. */
const holds = (size: number, value: unknown) => size > 4 || (size > 0 && value !== null);

/** What a step answered, or what the run got and gave. One that was too large to come along is loaded when somebody asks. */
function Value({ what, size, value, projectId, run, position }: { what: "input" | "result"; size: number; value: unknown; projectId: string; run: string; position: number }) {
  const [asked, setAsked] = useState(false);
  const missing = value === undefined || (value === null && size > 4);
  const q = useStep(projectId, run, position, missing && asked);
  const shown = missing ? (q.data && (what === "input" ? q.data.input : q.data.result)) : value;
  return (
    <div className="relative rounded-md bg-surface-2 py-1.5 pr-9 pl-2">
      {!missing || q.data ? (
        // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a scroll area must be reachable by keyboard (WCAG 2.1.1)
        <div tabIndex={0} className="k-ring max-h-80 overflow-auto rounded-xs outline-none select-text">
          <JsonTree value={shown ?? null} />
        </div>
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : asked ? (
        <Skeleton className="h-5 w-40" />
      ) : (
        <Button size="xs" variant="ghost" onClick={() => setAsked(true)}>
          Show the {what}, {bytes(size)}
        </Button>
      )}
      <CopyButton className="absolute top-1 right-1" what={`the ${what}`} text={() => (what === "input" ? ops.inputText(projectId, run) : ops.stepResult(projectId, run, position))} />
    </div>
  );
}

/** The headers that came with the call of its webhook, as the code has them. */
function Headers({ projectId, run }: { projectId: string; run: string }) {
  const [open, setOpen] = useState(false);
  const q = useStep(projectId, run, 0, open);
  return (
    <div className="mt-1 flex flex-col">
      <Button size="xs" variant="ghost" className="self-start" aria-expanded={open} onClick={() => setOpen((v) => !v)}>
        Headers <Chevron open={open} />
      </Button>
      <Fold open={open}>
        {q.data ? (
          // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a scroll area must be reachable by keyboard (WCAG 2.1.1)
          <div tabIndex={0} className="k-ring mt-1 max-h-56 overflow-auto rounded-md bg-surface-2 px-2 py-1.5 outline-none select-text">
            <JsonTree value={q.data.headers ?? {}} />
          </div>
        ) : q.isError ? (
          <Problem error={q.error} onRetry={() => q.refetch()} />
        ) : (
          <Skeleton className="mt-1 h-5 w-40" />
        )}
      </Fold>
    </div>
  );
}

/** What the run got, and what came of it: the first and the last row. */
function Ends({ r, k, name, says, size, what, value, error, open, onToggle, ui, status }: { r: WorkflowRunView; k: number; name: string; says: string; size: number; what: "input" | "result"; value: unknown; error?: WorkflowError; open: boolean; onToggle(): void; ui: FlowUi; status: RunStatus | undefined }) {
  const called = what === "input" && r.event === "webhook" && !r.parentId;
  const more: ReactNode =
    holds(size, value) || called ? (
      <>
        {holds(size, value) && <Value what={what} size={size} value={value} projectId={ui.projectId} run={r.id} position={0} />}
        {called && <Headers projectId={ui.projectId} run={r.id} />}
      </>
    ) : error ? (
      <Failure e={error} />
    ) : null;
  const inner = (
    <>
      {status ? <StatusGlyph status={status} /> : <span aria-hidden className="mx-auto size-1.5 rounded-full bg-fg-subtle" />}
      <span className="flex min-w-0 items-center gap-1.5">
        <span className="shrink-0 text-fg">{name}</span>
        {more && <Chevron open={open} />}
      </span>
      <span className="truncate text-2xs text-fg-subtle @max-lg:col-span-2 @max-lg:col-start-2" title={says}>
        {says}
      </span>
    </>
  );
  const head = cn(GRID, "h-11 content-center @lg:h-8", k < 0 ? "border-t border-line" : "");
  return (
    <motion.li initial={{ opacity: 0 }} animate={{ opacity: 1 }}>
      {more ? (
        <button type="button" data-step={k} aria-expanded={open} onClick={onToggle} className={cn(rowClass, head)}>
          {inner}
        </button>
      ) : (
        <div className={cn("px-2 text-xs", head)}>{inner}</div>
      )}
      {more && (
        <Fold open={open}>
          <div className="pr-2 pb-2.5 pl-8">{more}</div>
        </Fold>
      )}
    </motion.li>
  );
}
