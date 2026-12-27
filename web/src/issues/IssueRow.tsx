// One error in a list. Its height never changes: what is not there leaves its
// space, and a narrow list (the service's panel) drops columns, not lines.
import { Check } from "lucide-react";
import { motion } from "motion/react";
import type { MouseEvent, Ref } from "react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Tick } from "@/queues/parts";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { compact, firstSeen, nameOf, placeOf, times, titleOf } from "./logic";
import { DayBars, MoreButton, StatusChips, Who } from "./parts";
import type { IssueView } from "./types";

export interface RowProps {
  i: IssueView;
  now: number;
  /** Its service and environment, where the list has several. */
  place: boolean;
  active?: boolean;
  /** In the tab order without being the active one. */
  tab?: boolean;
  selected?: boolean;
  /** Says that it is resolved or ignored, where the list has every status. */
  status?: boolean;
  /** Something is selected, so every box shows. */
  selecting?: boolean;
  menu(): MenuEntry[];
  onOpen(e: MouseEvent): void;
  onToggle?(): void;
  onMenu?(): void;
  ref?: Ref<HTMLDivElement>;
}

export function IssueRow({ i, now, place, active, tab, selected, status, selecting, menu, onOpen, onToggle, onMenu, ref }: RowProps) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const at = placeOf(i);
  const seen = `First seen ${new Date(i.firstSeen).toLocaleString()}, last seen ${new Date(i.lastSeen).toLocaleString()}, ${times(i.count)}`;
  return (
    // The list has the keys (IssueList), as in the inbox.
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events
    <motion.div
      ref={ref}
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.98, y: reduce ? 0 : -8 }}
      animate={{ opacity: 1, scale: 1, y: 0 }}
      exit={{ opacity: 0, x: reduce ? 0 : 16, transition: { duration: 0.14 } }}
      transition={spring}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a rich row, not a native option
      role="option"
      aria-selected={!!selected}
      aria-label={`${titleOf(i)}, ${i.serviceName}, ${times(i.count)}`}
      tabIndex={active || tab ? 0 : -1}
      onPointerDown={(e) => e.shiftKey && e.preventDefault() /* no text selection on shift-click */}
      onClick={onOpen}
      onContextMenu={(e) => {
        onMenu?.();
        openContextMenu(e, menu);
      }}
      className={cn(
        "group flex h-14 cursor-default items-center gap-2.5 rounded-sm px-2 outline-none k-ring",
        "transition-colors duration-[calc(120ms*var(--k-dur,1))]",
        selected ? "bg-accent/12" : active ? "bg-tint/[0.05]" : "hover:bg-tint/[0.04]",
      )}
    >
      {onToggle && (
        // The mouse's way to select; Space and x do the same, and aria-selected says it.
        <span
          aria-hidden
          data-select
          onClick={(e) => {
            e.stopPropagation();
            onToggle();
          }}
          className={cn(
            "-my-2 -ml-2 grid h-14 w-8 shrink-0 place-items-center transition-opacity duration-[calc(140ms*var(--k-dur,1))] pointer-coarse:opacity-100",
            selected || selecting ? "opacity-100" : "opacity-40 group-hover:opacity-100",
          )}
        >
          <span className={cn("grid size-4 place-items-center rounded-[5px] shadow-[0_0_0_1px_var(--color-line-strong)] transition-[background-color,scale] duration-150 active:scale-90", selected && "bg-accent shadow-none")}>
            <Check size={11} strokeWidth={3} className={cn("text-on-accent transition-[opacity,scale] duration-150", selected ? "scale-100 opacity-100" : "scale-50 opacity-0")} />
          </span>
        </span>
      )}
      <span className="min-w-0 flex-1">
        <span className="flex h-5 min-w-0 items-center gap-2">
          <span className="min-w-0 truncate text-[13px] text-fg" title={i.type ? `${i.type}: ${i.message}` : i.message}>
            <span className={cn(i.type && "font-medium")}>{titleOf(i)}</span>
            {i.type && i.message && <span className="text-fg-muted"> {i.message}</span>}
          </span>
          <span className="flex shrink-0 gap-1">
            <StatusChips i={i} now={now} status={status} />
          </span>
        </span>
        <span className="flex h-4 min-w-0 items-center gap-2 text-2xs text-fg-subtle">
          {place && (
            <span className="max-w-48 shrink-0 truncate text-fg-muted" title={`${i.serviceName}, ${i.environmentName}`}>
              {i.serviceName}
              <span className="text-fg-subtle"> · {i.environmentName}</span>
            </span>
          )}
          {at && (
            <span className="hidden min-w-0 shrink truncate font-mono @xl:inline" title={at}>
              {at}
            </span>
          )}
          <span className="min-w-0 shrink-0 truncate @max-xl:shrink" title={firstSeen(i, now)}>
            {firstSeen(i, now)}
          </span>
        </span>
      </span>
      <DayBars day={i.day} className="hidden shrink-0 @lg:block" />
      <span className="tabular w-16 shrink-0 text-right" title={seen}>
        <Tick value={compact(i.count)} className="h-5 justify-items-end text-[13px] leading-5 text-fg" />
        <span className="block h-4 truncate text-2xs text-fg-subtle">{ago(i.lastSeen, now)}</span>
      </span>
      <Who person={i.assignee} />
      {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- only keeps a click on the button inside from opening the row */}
      <span onClick={(e) => e.stopPropagation()} className="hidden @lg:block">
        <MoreButton name={nameOf(i)} entries={menu()} className="opacity-0 transition-opacity group-hover:opacity-100 focus-visible:opacity-100 aria-expanded:opacity-100 pointer-coarse:opacity-100" />
      </span>
    </motion.div>
  );
}
