// One run in a list. Its height never changes: what is not there leaves its
// space, and a narrow list (the service's panel) drops columns, not lines.
import { Check } from "lucide-react";
import { motion } from "motion/react";
import { memo, type MouseEvent } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { MoreButton } from "@/issues/parts";
import { Tick } from "@/queues/parts";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { isOver, nameOf, oneLine, shortId, startedBy, atStep, stateOf, undoneText } from "./logic";
import { StatusGlyph } from "./parts";
import type { WorkflowRun } from "./types";

export interface RowProps {
  r: WorkflowRun;
  /** Why it is as it is, and how old it is: words, so that a clock draws only the rows whose words change. */
  said: string;
  age: string;
  /** Its service and environment, where the list has several. */
  place: string | undefined;
  active?: boolean;
  /** In the tab order without being the active one. */
  tab?: boolean;
  selected?: boolean;
  /** Something is selected, so every box shows. */
  selecting?: boolean;
  /** Always the same object. */
  on: RowActions;
}
export interface RowActions {
  ref(id: string, el: HTMLDivElement | null): void;
  open(r: WorkflowRun, e: MouseEvent): void;
  toggle(r: WorkflowRun): void;
  menu(r: WorkflowRun): MenuEntry[];
  /** It is the active one now. */
  point(r: WorkflowRun): void;
}

export const RunRow = memo(function RunRow({ r, said, age, place, active, tab, selected, selecting, on }: RowProps) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    // The list has the keys (RunList), as in the list of errors.
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events
    <motion.div
      ref={(el) => on.ref(r.id, el)}
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.98, y: reduce ? 0 : -8 }}
      animate={{ opacity: 1, scale: 1, y: 0 }}
      exit={{ opacity: 0, x: reduce ? 0 : 16, transition: { duration: 0.14 } }}
      transition={spring}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a rich row, not a native option
      role="option"
      aria-selected={!!selected}
      aria-label={`${nameOf(r)}, ${stateOf(r)}, ${r.serviceName}, started ${age}`}
      tabIndex={active || tab ? 0 : -1}
      onPointerDown={(e) => e.shiftKey && e.preventDefault() /* no text selection on shift-click */}
      onClick={(e) => on.open(r, e)}
      onContextMenu={(e) => {
        on.point(r);
        openContextMenu(e, () => on.menu(r));
      }}
      className={cn(
        "group flex h-12 cursor-default items-center gap-2.5 rounded-sm px-2 outline-none k-ring",
        "transition-colors duration-[calc(120ms*var(--k-dur,1))]",
        selected ? "bg-accent/12" : active ? "bg-tint/[0.05]" : "hover:bg-tint/[0.04]",
      )}
    >
      {/* The mouse's way to select; Space and x do the same, and aria-selected says it. */}
      <span
        aria-hidden
        data-select
        onClick={(e) => {
          e.stopPropagation();
          on.toggle(r);
        }}
        className={cn("-my-2 -ml-2 grid h-12 w-8 shrink-0 place-items-center transition-opacity duration-[calc(140ms*var(--k-dur,1))] pointer-coarse:opacity-100", selected || selecting ? "opacity-100" : "opacity-40 group-hover:opacity-100")}
      >
        <span className={cn("grid size-4 place-items-center rounded-[5px] shadow-[0_0_0_1px_var(--color-line-strong)] transition-[background-color,scale] duration-150 active:scale-90", selected && "bg-accent shadow-none")}>
          <Check size={11} strokeWidth={3} className={cn("text-on-accent transition-[opacity,scale] duration-150", selected ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
        </span>
      </span>
      <span title={stateOf(r)} className="inline-flex">
        <StatusGlyph status={r.status} />
      </span>
      <span className="min-w-0 flex-1">
        <span className="flex h-5 min-w-0 items-center gap-2">
          <span className="min-w-0 shrink truncate text-[13px] font-medium text-fg" title={r.workflow}>
            {oneLine(r.workflow, 120)}
          </span>
          <span className="min-w-0 shrink-[2] truncate font-mono text-2xs text-fg-subtle" title={r.key ?? r.id}>
            {r.key ? oneLine(r.key, 60) : shortId(r.id)}
          </span>
        </span>
        <span className="flex h-4 min-w-0 items-center gap-2 text-2xs text-fg-subtle">
          {said && <span className={cn("tabular min-w-0 truncate", isOver(r) || r.status === "stopped" ? "shrink" : "shrink-0", r.status === "failed" ? "text-danger" : r.status === "stopped" ? "text-warning" : "text-fg-muted")} title={said}>
            {said}
          </span>}
          {/* Why it stopped names the step, and needs the room. */}
          {!isOver(r) && r.status !== "stopped" && r.now && (
            <span className="min-w-0 shrink-[2] truncate font-mono" title={atStep(r)}>
              {oneLine(atStep(r)!, 60)}
            </span>
          )}
          {undoneText(r) && <span className="shrink-0 text-fg-muted">{undoneText(r)}</span>}
        </span>
      </span>
      {place && (
        <span className="hidden w-44 shrink-0 truncate text-2xs text-fg-subtle @2xl:block" title={place}>
          {place}
        </span>
      )}
      <span className="tabular hidden w-12 shrink-0 text-right text-2xs text-fg-subtle @lg:block" title={`${r.stepsDone} of ${r.steps} steps done`}>
        <Tick value={`${r.stepsDone}/${r.steps}`} className="justify-items-end" />
      </span>
      <span className="tabular w-16 shrink-0 text-right text-2xs text-fg-subtle" title={`Started ${startedBy(r)}, ${new Date(r.createdAt).toLocaleString()}`}>
        {age}
      </span>
      {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- only keeps a click on the button inside from opening the row */}
      <span onClick={(e) => e.stopPropagation()} className="hidden @lg:block">
        <MoreButton name={nameOf(r)} entries={() => on.menu(r)} className="opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100 aria-expanded:opacity-100 pointer-coarse:opacity-100" />
      </span>
    </motion.div>
  );
});
