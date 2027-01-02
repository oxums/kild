// The runs that fit the filters, with their bulk bar and keys. Like the list of
// errors (issues/IssueList), which it follows: what comes in never moves what
// somebody reads, and a selected row cannot slip away under the pointer.
//
// Keys: arrows (j, k) move, Shift extends, Space or x selects, Enter (o) opens,
// r retries, p pauses or continues, Delete cancels, Ctrl+A, Escape.
import { ArrowUp, Ban, CirclePause, CirclePlay, FilterX, MoreHorizontal, RotateCcw, Workflow as FlowIcon, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { Problem } from "@/data/parts";
import { hold } from "@/issues/logic";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { rangeIds } from "@/notify/logic";
import { useSetting } from "@/settings/store";
import { SlowSpinner } from "@/traces/TracesPage";
import { Button, IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Kbd } from "@/ui/kbd";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { fitting, noAct, queryOf, says, type FlowSearch } from "./logic";
import { allMenu, bulkMenu, runMenu, type FlowUi } from "./menus";
import * as ops from "./ops";
import { useClock } from "./parts";
import { useRuns } from "./queries";
import { RunRow, type RowActions } from "./RunRow";
import type { BulkAction, WorkflowRun } from "./types";

/** The focus is where letters mean something else. own: the runs themselves. */
const elsewhere = (t: EventTarget | null, own: HTMLElement | null) => {
  const el = t as HTMLElement | null;
  if (!el?.closest) return false;
  const box = el.closest("[role=listbox]");
  return el.isContentEditable || !!el.closest("input, textarea, select, [role=combobox]") || (!!box && box !== own);
};
/** A dialog, menu or popover has the keyboard: the list's keys stay out of its way. */
const overlayOpen = () => !!document.querySelector("[role=dialog],[role=alertdialog],[role=menu]");
/** This close to its start, the list counts as at the top. */
const TOP = 8;

interface Props {
  ui: FlowUi;
  search: FlowSearch;
  /** The page, whose keys work wherever the focus is. */
  page: boolean;
  /** The filters, which share their line with the bulk bar. */
  filters: ReactNode;
  /** Environments the list is of: for the actions on all of them. */
  envs: readonly string[];
  onClear(): void;
}

export function RunList({ ui, search, page, filters, envs, onClear }: Props) {
  const query = queryOf(search);
  const res = useRuns(ui.projectId, query, true);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const loaded = res.data?.pages.flatMap((p) => p.items) ?? [];
  const byId = new Map(loaded.map((r) => [r.id, r]));
  const clock = useSetting("ui.workflows.clock");
  // Only a list with a countdown in it needs every second.
  const now = useClock(loaded.some((r) => r.nextAt) ? clock : 15_000);

  // ---- what is shown while someone reads further down
  const scroller = useRef<HTMLDivElement>(null);
  const [atTop, setAtTop] = useState(true);
  const filterKey = JSON.stringify(query);
  const [held, setHeld] = useState<{ key: string; ids: string[] }>({ key: filterKey, ids: [] });
  // Somebody points at a row or has the focus in the list: what comes now must not move it, also at the top.
  const [reading, setReading] = useState(false);
  const next = hold(held.key === filterKey ? held.ids : [], [...byId.keys()], atTop && !reading);
  if (held.key !== filterKey || next.ids.length !== held.ids.length || next.ids.some((id, k) => id !== held.ids[k])) setHeld({ key: filterKey, ids: next.ids });
  const items = next.ids.flatMap((id) => byId.get(id) ?? []);
  const shown = items.map((r) => r.id);
  const toTop = () => {
    scroller.current?.scrollTo({ top: 0, behavior: reduce ? "auto" : "smooth" });
    setAtTop(true);
    setReading(false);
  };
  useEffect(() => {
    scroller.current?.scrollTo?.({ top: 0 });
  }, [filterKey]);

  // ---- selection
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const [active, setActive] = useState<string | null>(null);
  const anchor = useRef<string | null>(null);
  const rows = useRef(new Map<string, HTMLDivElement>());
  const sel = items.filter((r) => selected.has(r.id));
  const current = active && byId.has(active) ? active : null;
  const clear = () => setSelected(new Set());
  const toggle = (id: string) => {
    anchor.current = id;
    setActive(id);
    setSelected((s) => {
      const n = new Set(s);
      if (!n.delete(id)) n.add(id);
      return n;
    });
  };
  const focusRow = (id: string) => {
    setActive(id);
    const el = rows.current.get(id);
    el?.focus({ preventScroll: true });
    el?.scrollIntoView({ block: "nearest" });
  };
  const open = (r: WorkflowRun) => {
    setActive(r.id);
    ui.open(r.id);
  };

  const many = (a: BulkAction) => ops.actMany(ui.projectId, a, { ids: fitting(sel, a).map((r) => r.id) }).then((ok) => void (ok && clear()));
  const noMany = (a: BulkAction) => sel.map((r) => ui.no(r.environmentId)).find(Boolean) || (!fitting(sel, a).length && "None of them is in a state for it");
  /** A key does it to the selected ones, or to the one with the focus. */
  const byKey = (a: BulkAction) => {
    const one = current ? byId.get(current)! : undefined;
    const no = sel.length ? noMany(a) : one ? ui.no(one.environmentId) || noAct(one, a) : "Select a run first";
    if (no) return void toast({ id: "workflows-refused", title: "Not possible", description: no, tone: "info" });
    void (sel.length ? many(a) : ops.act(ui.projectId, one!, a));
  };
  const holdKey = () => {
    const list = sel.length ? sel : current ? [byId.get(current)!] : [];
    byKey(list.length && list.every((r) => r.status === "paused" || r.status === "stopped") ? "resume" : "pause");
  };

  /** Answers whether the key was the list's. */
  const onKey = (e: { key: string; shiftKey: boolean; metaKey: boolean; ctrlKey: boolean; altKey: boolean; target: EventTarget | null }): boolean => {
    if (elsewhere(e.target, scroller.current) || overlayOpen() || e.altKey) return false;
    const k = e.key;
    // A button with the focus keeps its own keys.
    if ((k === "Enter" || k === " ") && (e.target as HTMLElement | null)?.closest?.("button, a, [role=radio]")) return false;
    const step = (d: 1 | -1) => {
      const at = current ? shown.indexOf(current) : -1;
      const id = shown[at < 0 ? 0 : Math.max(0, Math.min(shown.length - 1, at + d))];
      if (!id) return;
      if (e.shiftKey) {
        anchor.current ??= current ?? id;
        setSelected(new Set(rangeIds(shown, anchor.current, id)));
      } else anchor.current = id;
      focusRow(id);
    };
    if (e.metaKey || e.ctrlKey) {
      if (k !== "a" || !shown.length) return false;
      setSelected(new Set(shown));
    } else if (k === "ArrowDown" || k === "j" || k === "J") step(1);
    else if (k === "ArrowUp" || k === "k" || k === "K") step(-1);
    else if ((k === " " || k === "x") && current) toggle(current);
    else if ((k === "Enter" || k === "o") && current) open(byId.get(current)!);
    else if (k === "r") byKey("retry");
    else if (k === "p") holdKey();
    else if (k === "Delete" || k === "Backspace") byKey("cancel");
    else if (k === "Escape" && sel.length) clear();
    else return false;
    return true;
  };
  const onPageKey = useEffectEvent((e: KeyboardEvent) => {
    if (!e.defaultPrevented && onKey(e)) e.preventDefault();
  });
  useEffect(() => {
    if (!page) return; // beside the canvas, whose keys these are too: only with the focus inside (below)
    const on = (e: KeyboardEvent) => onPageKey(e);
    window.addEventListener("keydown", on);
    return () => window.removeEventListener("keydown", on);
  }, [page]);

  const click = (r: WorkflowRun, e: MouseEvent) => {
    if (e.shiftKey) {
      setSelected(new Set(rangeIds(shown, anchor.current ?? current ?? r.id, r.id)));
      return setActive(r.id);
    }
    if (e.metaKey || e.ctrlKey) return toggle(r.id);
    anchor.current = r.id;
    open(r);
  };
  const menuOf = (r: WorkflowRun) => (sel.length > 1 && selected.has(r.id) ? bulkMenu(sel, ui, clear) : runMenu(r, ui));

  // The rows get the same functions every time, so a clock or one changed run draws only what is different.
  const latest = useRef({ click, toggle, menuOf });
  useLayoutEffect(() => {
    latest.current = { click, toggle, menuOf };
  });
  const [on] = useState<RowActions>(() => ({
    ref: (id, el) => void (el ? rows.current.set(id, el) : rows.current.delete(id)),
    open: (r, e) => latest.current.click(r, e),
    toggle: (r) => latest.current.toggle(r.id),
    menu: (r) => latest.current.menuOf(r),
    point: (r) => setActive(r.id),
  }));

  // ---- the next page, as its place comes near
  const sentinel = useRef<HTMLDivElement>(null);
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = res;
  useEffect(() => {
    const el = sentinel.current;
    if (!el || !hasNextPage) return;
    const io = new IntersectionObserver((es) => es[0]?.isIntersecting && !isFetchingNextPage && void fetchNextPage(), { root: scroller.current, rootMargin: "300px" });
    io.observe(el);
    return () => io.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  const filtered = !!(search.q || search.deployment || search.per || search.workflow || search.status || (page && (search.env || search.service)));
  const noAll = envs.length && envs.every((e) => ui.no(e)) ? ui.no(envs[0]!) : false;
  const bulk = [
    ["Retry", RotateCcw, "retry", "r"],
    ["Continue", CirclePlay, "resume", "p"],
    ["Pause", CirclePause, "pause", "p"],
    ["Cancel", Ban, "cancel", "delete"],
  ] as const;

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the keys of the list inside, where the canvas has the same ones
    <div
      className="flex min-h-0 flex-1 flex-col gap-2"
      onKeyDown={(e) => {
        if (page || e.defaultPrevented || !onKey(e)) return;
        e.preventDefault();
        e.stopPropagation();
      }}
    >
      {/* Filters and the bulk bar share one cell and crossfade, so selecting moves nothing. */}
      <div className="grid shrink-0 items-center [&>*]:col-start-1 [&>*]:row-start-1">
        <div className={cn("flex min-w-0 flex-wrap items-center gap-2 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out", sel.length ? "pointer-events-none translate-y-1 opacity-0" : "opacity-100")} inert={!!sel.length}>
          {filters}
          <SlowSpinner on={res.isFetching && !isFetchingNextPage} />
          <DropdownMenu align="end" trigger={<IconButton label="All of these runs" icon={MoreHorizontal} size="icon-sm" />} entries={allMenu(query, search.status, ui, noAll)} />
        </div>
        <div role="toolbar" aria-label="Selected runs" className={cn("flex min-w-0 items-center justify-end gap-1 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out", sel.length ? "opacity-100" : "pointer-events-none -translate-y-1 opacity-0")} inert={!sel.length}>
          <span className="tabular mr-auto truncate pl-1 text-xs text-fg-muted">{sel.length} selected</span>
          {bulk.map(([label, icon, a, k]) => {
            const no = noMany(a);
            return (
              <Tip key={a} content={no || label} shortcut={no ? undefined : [k]}>
                <span className="inline-flex">
                  <Button aria-label={label} variant="ghost" icon={icon} size="icon-sm" disabled={!!no} onClick={() => many(a)} />
                </span>
              </Tip>
            );
          })}
          <DropdownMenu align="end" trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" />} entries={() => bulkMenu(sel, ui, clear)} />
          <IconButton label="Clear selection" shortcut={["esc"]} icon={X} size="icon-sm" onClick={clear} />
        </div>
      </div>

      <div className="relative flex min-h-0 flex-1 flex-col">
        <AnimatePresence>
          {next.fresh > 0 && (
            <motion.div
              className="absolute inset-x-0 top-2 z-10 mx-auto w-max"
              initial={{ opacity: 0, y: reduce ? 0 : -12, scale: reduce ? 1 : 0.9 }}
              animate={{ opacity: 1, y: 0, scale: 1 }}
              exit={{ opacity: 0, y: reduce ? 0 : -8, transition: { duration: 0.12 } }}
              transition={spring}
            >
              <Button size="xs" variant="primary" icon={ArrowUp} onClick={toTop} className="tabular rounded-full shadow-pop">
                {next.fresh} new
              </Button>
            </motion.div>
          )}
        </AnimatePresence>
        <div
          ref={scroller}
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select
          role="listbox"
          tabIndex={-1}
          aria-label="Runs"
          aria-multiselectable
          aria-busy={res.isPending}
          onScroll={(e) => setAtTop(e.currentTarget.scrollTop < TOP)}
          onPointerMove={() => setReading(true)}
          onPointerLeave={(e) => setReading(e.currentTarget.contains(document.activeElement))}
          onFocus={() => setReading(true)}
          onBlur={(e) => !e.currentTarget.contains(e.relatedTarget) && setReading(e.currentTarget.matches(":hover"))}
          className="min-h-0 flex-1 overflow-x-hidden overflow-y-auto rounded-lg bg-surface p-1 shadow-[0_0_0_1px_var(--color-line)] outline-none"
        >
          {res.isPending ? (
            <RunSkeleton />
          ) : res.isError && !loaded.length ? (
            <Problem error={res.error} onRetry={() => res.refetch()} className="m-2" />
          ) : !items.length && !hasNextPage ? (
            filtered ? (
              <EmptyState
                icon={FilterX}
                title="No run matches"
                action={
                  <Button size="sm" icon={X} onClick={onClear}>
                    Clear filters
                  </Button>
                }
              />
            ) : (
              <EmptyState
                icon={FlowIcon}
                title="No runs yet"
                body="A run begins with a request, an event or a schedule."
                action={
                  <Button size="sm" variant="primary" onClick={() => ui.askStart()}>
                    Run a workflow
                  </Button>
                }
              />
            )
          ) : (
            <AnimatePresence initial={false} mode="popLayout">
              {items.map((r, k) => (
                <RunRow
                  key={r.id}
                  r={r}
                  said={says(r, now)}
                  age={ago(r.createdAt, now)}
                  place={page ? `${r.serviceName}, ${ui.envName(r.environmentId)}` : undefined}
                  active={current === r.id}
                  // Something must be in the tab order before the first arrow key.
                  tab={!current && k === 0}
                  selected={selected.has(r.id)}
                  selecting={sel.length > 0}
                  on={on}
                />
              ))}
            </AnimatePresence>
          )}
          {/* Its space is always there, so the next page pushes nothing. */}
          {!!items.length && (
            <div ref={sentinel} className="flex h-9 items-center justify-center gap-2 text-2xs text-fg-subtle">
              {res.isFetchNextPageError ? (
                <Button size="xs" variant="ghost" onClick={() => fetchNextPage()}>
                  Couldn't load more. Try again
                </Button>
              ) : (
                <SlowSpinner on={isFetchingNextPage} />
              )}
            </div>
          )}
        </div>
      </div>
      {page && (
        <div className="hidden h-6 shrink-0 items-center gap-3 overflow-hidden text-2xs text-fg-subtle @2xl:flex">
          {([[["up", "down"], "move"], [["enter"], "open"], [["r"], "retry"], [["p"], "pause, continue"], [["x"], "select"]] as const).map(([keys, what]) => (
            <span key={what} className="flex shrink-0 items-center gap-1">
              {keys.map((k) => (
                <Kbd key={k} keys={[k]} />
              ))}
              {what}
            </span>
          ))}
        </div>
      )}
    </div>
  );
}

function RunSkeleton() {
  return Array.from({ length: 8 }, (_, k) => (
    <div key={k} className="flex h-12 items-center gap-2.5 pr-2 pl-8">
      <Skeleton className="size-3.5 rounded-full" />
      <div className="flex-1 space-y-1.5">
        <Skeleton className="h-3.5 w-2/5" />
        <Skeleton className="h-3 w-1/4" />
      </div>
      <Skeleton className="h-3 w-12" />
    </div>
  ));
}
