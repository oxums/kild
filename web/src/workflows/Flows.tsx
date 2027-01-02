// The workflows of a project: a card for each, with its last runs as squares,
// what goes on now and a Run button. Below them the older versions of an app
// that are kept because runs began in them.
import { ChartSpline, Inbox, ListOrdered, Play, Webhook } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { Problem } from "@/data/parts";
import { MoreButton, Sha } from "@/issues/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Tick } from "@/queues/parts";
import { Chip } from "@/team/parts";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { hasLine, HOOK, limitText, num, oneLine, rateText, runs, triggers, type RunTab } from "./logic";
import { flowMenu, hookMenu, idOf, versionMenu, type FlowUi } from "./menus";
import * as ops from "./ops";
import { RunSquares, useClock } from "./parts";
import type { Workflow, WorkflowOldVersion } from "./types";

const card = "rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]";

export function Flows({ list, versions, ui, place, pending, error, onRetry, empty }: { list: Workflow[]; versions: WorkflowOldVersion[]; ui: FlowUi; /** Names service and environment. */ place: boolean; pending: boolean; error: unknown; onRetry(): void; empty: ReactNode }) {
  const now = useClock(15_000);
  if (pending)
    return (
      <div className={grid} aria-busy aria-label="Loading the workflows">
        {[0, 1, 2, 3].map((k) => (
          <Skeleton key={k} className="h-[88px] rounded-lg" />
        ))}
      </div>
    );
  if (error) return <Problem error={error} onRetry={onRetry} />;
  if (!list.length && !versions.length) return empty;
  return (
    <div className="flex min-h-0 flex-1 flex-col gap-5 overflow-y-auto p-px">
      {list.length ? (
        <ul className={grid}>
          <AnimatePresence initial={false} mode="popLayout">
            {list.map((w) => (
              <Card key={`${w.serviceId}/${w.name}`} w={w} now={now} ui={ui} place={place} />
            ))}
          </AnimatePresence>
        </ul>
      ) : (
        empty
      )}
      {!!versions.length && <Versions list={versions} now={now} ui={ui} place={place} />}
    </div>
  );
}
const grid = "grid shrink-0 grid-cols-1 gap-2 @4xl:grid-cols-2";

const COUNTS: { tab: RunTab; of(c: Workflow["counts"]): number; label: string; tip: string; tone: string }[] = [
  { tab: "active", of: (c) => c.running + c.waiting, label: "active", tip: "Running, or waiting for a time, an event, another run or its turn", tone: "text-fg" },
  { tab: "hold", of: (c) => c.paused + c.stopped, label: "on hold", tip: "Paused or stopped: they wait for somebody", tone: "text-warning" },
  { tab: "failed", of: (c) => c.failed, label: "failed", tip: "Failed runs that are still kept", tone: "text-danger" },
];

function Card({ w, now, ui, place }: { w: Workflow; now: number; ui: FlowUi; place: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const no = ui.no(w.environmentId) || (w.old && "The running version does not have it");
  const at = { env: w.environmentId, service: w.serviceId, workflow: w.name };
  const on = triggers(w);
  const limits = [...(w.limit ? [limitText(w.limit)] : []), ...(w.rate ? [rateText(w.rate)] : [])];
  return (
    // The whole card opens its runs; the button with its name is the way for the keyboard.
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-noninteractive-element-interactions
    <motion.li
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.97 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.97, transition: { duration: 0.14 } }}
      transition={spring}
      onClick={() => ui.show(at)}
      onContextMenu={(e) => openContextMenu(e, () => flowMenu(w, ui))}
      className={cn(card, "group grid h-[88px] cursor-default grid-cols-[minmax(0,1fr)_auto] content-between gap-x-3 p-3 transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-surface-2")}
    >
      <div className="min-w-0">
        <div className="flex h-5 min-w-0 items-center gap-2">
          <button type="button" onClick={(e) => (e.stopPropagation(), ui.show(at))} className="min-w-0 truncate rounded-xs text-left text-[13px] font-medium text-fg outline-none k-ring" title={w.name}>
            {oneLine(w.name, 120)}
          </button>
          {w.old && (
            <Tip content="The running version does not have it. It is listed while it has runs in progress.">
              <span className="inline-flex">
                <Chip>Not in this version</Chip>
              </span>
            </Tip>
          )}
        </div>
        <p className="flex h-4 min-w-0 gap-2 text-2xs leading-4 whitespace-nowrap text-fg-subtle">
          {place && (
            <span className="min-w-0 truncate text-fg-muted">
              {w.serviceName}, {ui.envName(w.environmentId)}
            </span>
          )}
          <Sources w={w} ui={ui} />
          {on.length > 0 && (
            <span className={cn("min-w-0 truncate font-mono", (limits.length > 0 || w.queues.length > 0 || !!w.webhook) && "@max-lg:hidden")} title={on.join("\n")}>
              {on.map((t) => oneLine(t, 40)).join(", ")}
            </span>
          )}
          {!on.length && !w.webhook && !w.queues.length && !place && !limits.length && "Starts with a request"}
          {limits.length > 0 && (
            <Tip content={[...limits, hasLine(w) ? "Show who waits for whom" : "Show what runs"].join(". ")}>
              <button type="button" onClick={(e) => (e.stopPropagation(), ui.show({ line: idOf(w) }))} className="tabular inline-flex min-w-0 shrink-0 items-center gap-1 rounded-xs text-fg-muted outline-none hover:text-accent k-ring @max-lg:shrink">
                <ListOrdered size={11} aria-hidden className="shrink-0" />
                <span className={cn("min-w-0 truncate", !!w.queued && "@max-lg:hidden")}>
                  {limits[0]}
                  {!!w.queued && ","}
                </span>
                {!!w.queued && (
                  <span className="inline-flex shrink-0 gap-1 text-queued">
                    <Tick value={num(w.queued)} /> waiting
                  </span>
                )}
              </button>
            </Tip>
          )}
        </p>
      </div>
      {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- only keeps a click on the buttons inside from opening the runs */}
      <div className="flex items-start gap-1" onClick={(e) => e.stopPropagation()}>
        <MoreButton name={w.name} entries={() => flowMenu(w, ui)} className="size-6 opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100 aria-expanded:opacity-100 pointer-coarse:opacity-100" />
        <IconButton label="Open in query" icon={ChartSpline} size="icon-sm" onClick={() => ops.openQuery(ui.projectId, w)} className="size-6 opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100 pointer-coarse:hidden" />
        <Tip content={no} disabled={!no}>
          <span className="inline-flex">
            <Button size="xs" icon={Play} disabled={!!no} onClick={() => ui.askStart(w)}>
              Run
            </Button>
          </span>
        </Tip>
      </div>
      <div className="col-span-2 flex h-6 min-w-0 items-center justify-between gap-3">
        <span className="flex min-w-0 items-center gap-1">
          {COUNTS.map((c) => {
            const n = c.of(w.counts);
            return (
              <Tip key={c.tab} content={c.tip}>
                <button
                  type="button"
                  disabled={!n}
                  onClick={(e) => (e.stopPropagation(), ui.show({ ...at, status: c.tab }))}
                  className={cn("tabular -ml-1 inline-flex h-6 min-w-16 items-center gap-1 rounded-xs px-1 text-2xs outline-none transition-[background-color,opacity] duration-[calc(140ms*var(--k-dur,1))] k-ring", n ? "text-fg-muted hover:bg-tint/[0.06]" : "opacity-45")}
                >
                  <Tick value={String(n)} className={n ? c.tone : "text-fg-subtle"} /> {c.label}
                </button>
              </Tip>
            );
          })}
        </span>
        <RunSquares last={w.last} now={now} onOpen={ui.open} />
      </div>
    </motion.li>
  );
}

const source = "inline-flex min-w-0 items-center gap-1 rounded-xs outline-none transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:text-accent k-ring";

/** What starts it from outside: its webhook and its queues, red when nothing comes through. */
function Sources({ w, ui }: { w: Workflow; ui: FlowUi }) {
  const h = w.webhook;
  const no = h && ui.no(w.environmentId);
  return (
    <>
      {h && (
        <Tip content={no || (h.noSecret ? "Every call is refused, because the secret to check them with is missing" : h.check === "open" ? "Anyone with its address can start it" : `${HOOK[h.check].by}. Show its address and last calls`)}>
          <button
            type="button"
            disabled={!!no}
            onClick={(e) => (e.stopPropagation(), ui.show({ hook: idOf(w) }))}
            onContextMenu={(e) => (e.stopPropagation(), openContextMenu(e, () => hookMenu(w, ui)))}
            className={cn(source, "shrink-0", h.noSecret ? "text-danger" : h.check === "open" ? "text-warning" : "text-fg-muted")}
          >
            <Webhook size={11} aria-hidden className="shrink-0" />
            {h.noSecret ? "Webhook, no secret" : h.check === "open" ? "Webhook, not checked" : "Webhook"}
          </button>
        </Tip>
      )}
      {w.queues.map((q) => (
        <Tip key={q.name} content={q.problem ?? `Its messages start it${q.id ? ". Open the queue" : ""}`}>
          <button type="button" aria-disabled={!q.id} onClick={(e) => (e.stopPropagation(), q.id && ops.openQueue(ui.projectId, w.environmentId, q.id))} className={cn(source, w.queues.length === 1 && "max-w-32 shrink-0", q.problem ? "text-danger" : "text-fg-muted", !q.id && ["cursor-default", q.problem ? "hover:text-danger" : "hover:text-fg-muted"])}>
            <Inbox size={11} aria-hidden className="shrink-0" />
            <span className="sr-only">Queue</span>
            <span className="min-w-0 truncate font-mono">{q.name}</span>
          </button>
        </Tip>
      ))}
    </>
  );
}

const STATE: Record<WorkflowOldVersion["state"], [string, string]> = {
  serving: ["Still serves", "It gets requests too, as during a stepwise release."],
  finishing: ["Ends its steps", "It was replaced just now."],
  asleep: ["Asleep", "It starts when one of its runs goes on."],
  waking: ["Starts", "One of its runs goes on."],
  awake: ["Awake", "It runs for its runs alone."],
  gone: ["Gone", "Its runs stop, or move to the current version, when they go on (workflows.versions.on_gone)."],
};

function Versions({ list, now, ui, place }: { list: WorkflowOldVersion[]; now: number; ui: FlowUi; place: boolean }) {
  return (
    <section aria-label="Older versions" className="flex flex-col gap-2">
      <Tip content="A run stays in the version of the app it began in. These are kept for theirs, and go when the last one is over." side="right">
        <h2 className="w-max cursor-default text-xs font-medium text-fg-muted">Older versions</h2>
      </Tip>
      <ul className={cn(card, "overflow-hidden")}>
        {list.map((v) => (
          // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu is a shortcut; its button is in the row
          <li key={v.deploymentId} onContextMenu={(e) => openContextMenu(e, () => versionMenu(v, ui))} className="flex h-9 items-center gap-2.5 border-line px-3 text-xs not-first:border-t">
            <button type="button" onClick={() => ops.openVersion(ui.projectId, v)} className="min-w-0 rounded-xs text-fg outline-none hover:text-accent k-ring">
              <Sha d={{ id: v.deploymentId, commitSha: v.commitSha, title: v.title ?? "", createdAt: v.createdAt ?? "" } as Parameters<typeof Sha>[0]["d"]} />
            </button>
            <Tip content={v.unreachable ?? STATE[v.state][1]}>
              <span className="inline-flex">
                <Chip tone={v.unreachable ? "warn" : "neutral"}>{v.unreachable ? "Not reached" : STATE[v.state][0]}</Chip>
              </span>
            </Tip>
            {place && <span className="min-w-0 truncate text-2xs text-fg-subtle max-sm:hidden">{`${v.serviceName}, ${ui.envName(v.environmentId)}`}</span>}
            <span className="ml-auto shrink-0 text-2xs text-fg-subtle max-sm:hidden">
              {v.endsAt && (
                <span title={`Nobody goes on with its runs: it ends ${new Date(v.endsAt).toLocaleString()} (workflows.versions.max_age)`}>
                  Ends {new Date(v.endsAt).toLocaleDateString(undefined, { month: "short", day: "numeric" })}
                </span>
              )}
              {!v.endsAt && v.createdAt && ago(v.createdAt, now)}
            </span>
            <Button size="xs" variant="ghost" className="tabular shrink-0 max-sm:ml-auto" onClick={() => ui.show({ env: v.environmentId, deployment: v.deploymentId })}>
              {runs(v.runs)}
            </Button>
            <MoreButton name={v.title || v.deploymentId} entries={versionMenu(v, ui)} className="size-6" />
          </li>
        ))}
      </ul>
    </section>
  );
}

