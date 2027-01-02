// Who waits for whom in a workflow with limits, at ?line=<service>/<workflow>:
// a row for each value the limits count apart (a customer), with its places,
// how many of its runs wait, and what holds back the next one.
import { ListOrdered } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { Problem } from "@/data/parts";
import { MoreButton, Note } from "@/issues/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { Tick } from "@/queues/parts";
import { SettingText } from "@/settings/SettingLink";
import { MeterBar } from "@/team/parts";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { hasLine, left, limitText, NO_KEY, num, oneLine, perWord, rateText } from "./logic";
import { idOf, lineMenu, type FlowUi } from "./menus";
import { useClock } from "./parts";
import { useLine, useOverview } from "./queries";
import type { Workflow, WorkflowLine, WorkflowLineKey, WorkflowTurn } from "./types";

/** What holds back the next run. of: whose places they are. */
export function holds(x: Pick<WorkflowTurn, "by" | "nextAt">, l: Pick<Workflow, "limit" | "rate">, of: string, now: number): string {
  if (x.by === "total") return `All ${num(l.limit?.total ?? 0)} places are taken, over every ${perWord(l.limit?.per) || "run"}`;
  if (x.by === "atOnce") return `${l.limit?.atOnce === 1 ? "The one place" : l.limit?.atOnce === 2 ? "Both places" : `All ${num(l.limit?.atOnce ?? 0)} places`}${of ? ` of ${of}` : ""} ${l.limit?.atOnce === 1 ? "is" : "are"} taken`;
  const due = x.nextAt ? Date.parse(x.nextAt) - now : 0;
  if (x.by === "rate" && l.rate) return `${rateText(l.rate)}, the next one ${due > 0 ? `in ${left(due)}` : "now"}`;
  return "The next one goes on now";
}

export function LineSheet({ ui, id, onClose }: { ui: FlowUi; id: string | undefined; onClose(): void }) {
  // What was shown stays while the sheet slides out.
  const [last, setLast] = useState(id);
  if (id && id !== last) setLast(id);
  const cut = last?.indexOf("/") ?? -1;
  const [service, name] = [last?.slice(0, cut) ?? "", last?.slice(cut + 1) ?? ""];
  const all = useOverview(ui.projectId).data;
  const w = all?.workflows.find((x) => idOf(x) === last);
  const q = useLine(ui.projectId, service, name, !!id);
  const limits = w && [...(w.limit ? [limitText(w.limit)] : []), ...(w.rate ? [rateText(w.rate)] : [])];
  return (
    <Sheet
      open={!!id}
      onOpenChange={(o) => !o && onClose()}
      title={<span className="line-clamp-2 wrap-anywhere">{oneLine(name, 120) || "Who waits"}</span>}
      // Its line is there without it too, so what comes moves nothing.
      description={limits?.join(". ") || "\u00a0"}
    >
      {all && (!w || !(w.limit || w.rate)) ? (
        <EmptyState
          icon={ListOrdered}
          title={w ? "No limits" : "This workflow is gone"}
          body={w ? "The running version lets its runs go on as they come. Limits are set in its code, with limit and rate." : "The running version does not have it. Or you may not see its environment."}
          action={
            <Button size="sm" onClick={onClose}>
              Show the workflows
            </Button>
          }
        />
      ) : q.data && w ? (
        <Body w={w} v={q.data} ui={ui} />
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <div className="flex flex-col gap-1" aria-busy aria-label="Loading who waits">
          <Skeleton className="mb-3 h-5 w-40" />
          {[0, 1, 2, 3].map((k) => (
            <Skeleton key={k} className="h-12" />
          ))}
        </div>
      )}
    </Sheet>
  );
}

function Body({ w, v, ui }: { w: Workflow; v: WorkflowLine; ui: FlowUi }) {
  const now = useClock(1000);
  const word = perWord(w.limit?.per || w.rate?.per);
  // Without per the one row below has it.
  const total = w.limit?.per ? w.limit.total : undefined;
  const none = v.keys.find((k) => k.key === NO_KEY);
  return (
    <div className="flex flex-col gap-3">
      <div className="tabular flex h-5 items-center gap-3 text-fg-muted">
        <span className="flex items-center gap-1">
          <Tick value={total ? `${num(v.running)}/${num(total)}` : num(v.running)} className="text-fg" /> running
          {!!total && <MeterBar fill={Math.min(1, v.running / total)} tone="ok" label={`${num(v.running)} of all ${num(total)} places taken`} className="ml-1 h-1 w-16" />}
        </span>
        {hasLine(w) && (
          <span className="flex gap-1">
            <Tick value={num(v.waiting)} className={v.waiting ? "text-queued" : "text-fg"} /> waiting
          </span>
        )}
      </div>
      {v.keys.length ? (
        <ul className="-mx-2">
          <AnimatePresence initial={false} mode="popLayout">
            {v.keys.map((k) => (
              <KeyRow key={k.key} w={w} k={k} now={now} ui={ui} />
            ))}
          </AnimatePresence>
        </ul>
      ) : (
        <p className="py-10 text-center text-fg-subtle">Nothing runs, and nothing waits</p>
      )}
      {v.more > 0 && (
        <p className="text-xs text-fg-subtle">
          <SettingText text={`${num(v.more)} more with fewer waiting runs (workflows.limit.keys_shown)`} scope={`project:${ui.projectId}`} />
        </p>
      )}
      {none && (
        <Note>
          {/* The path as it is in the code, to look for. */}
          Some events have no <span className="font-mono text-fg">{w.limit?.per || w.rate?.per}</span>. Their runs share the places of one {word}.
        </Note>
      )}
    </div>
  );
}

function KeyRow({ w, k, now, ui }: { w: Workflow; k: WorkflowLineKey; now: number; ui: FlowUi }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const word = perWord(w.limit?.per || w.rate?.per);
  const name = k.key === NO_KEY ? `No ${word}` : k.key ? oneLine(k.key, 120) : "All runs";
  // Places of its own, or the ones that all share when there is nothing it is counted under.
  const most = w.limit?.atOnce ?? (w.limit && !w.limit.per ? w.limit.total : undefined);
  const show = () => ui.show({ env: w.environmentId, service: w.serviceId, workflow: w.name, per: k.key || undefined });
  // That its own places or those of all are taken is what the bars show.
  const due = k.by === "rate" && k.nextAt ? Date.parse(k.nextAt) - now : 0;
  const says = !k.waiting ? "Nobody waits" : due > 0 ? `Next start in ${left(due)}` : `First one waits ${left(k.since ? now - Date.parse(k.since) : 0)}`;
  return (
    // The whole row opens its runs; the button with its name is the way for the keyboard.
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-noninteractive-element-interactions
    <motion.li
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.98 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, transition: { duration: 0.14 } }}
      transition={spring}
      onClick={show}
      onContextMenu={(e) => openContextMenu(e, () => lineMenu(w, k, ui))}
      className="group flex h-12 cursor-default items-center gap-3 rounded-sm px-2 transition-colors duration-[calc(120ms*var(--k-dur,1))] hover:bg-tint/[0.04]"
    >
      <span className="min-w-0 flex-1">
        <button type="button" onClick={(e) => (e.stopPropagation(), show())} title={k.key || undefined} className="block h-5 max-w-full truncate rounded-xs text-left text-[13px] font-medium text-fg outline-none k-ring">
          {name}
        </button>
        <span className="tabular block h-4 truncate text-2xs text-fg-subtle">
          {says}
          {!!k.waiting && <span className="sr-only">. {holds(k, w, "", now)}</span>}
        </span>
      </span>
      <span className="tabular flex w-20 shrink-0 flex-col items-end gap-1 text-2xs text-fg-subtle">
        <span className="flex gap-1">
          <Tick value={most ? `${num(k.running)}/${num(most)}` : num(k.running)} className="text-fg-muted" /> running
        </span>
        {most ? <MeterBar fill={Math.min(1, k.running / most)} tone="ok" label={`${num(k.running)} of ${num(most)} places taken`} className="h-1 w-full" /> : null}
      </span>
      <span className="tabular flex w-20 shrink-0 justify-end gap-1 max-sm:w-16 text-2xs text-fg-subtle">
        {hasLine(w) && (
          <>
            <Tick value={num(k.waiting)} className={k.waiting ? "text-queued" : "text-fg-muted"} /> waiting
          </>
        )}
      </span>
      {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- only keeps a click on the button inside from opening the row */}
      <span onClick={(e) => e.stopPropagation()}>
        <MoreButton name={name} entries={() => lineMenu(w, k, ui)} className="opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100 aria-expanded:opacity-100 pointer-coarse:opacity-100" />
      </span>
    </motion.li>
  );
}
