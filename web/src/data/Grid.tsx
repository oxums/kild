"use no memo";
/* oxlint-disable jsx-a11y/prefer-tag-over-role -- a virtualised grid of absolutely placed rows; <table> rows can't be laid out that way */
// The results grid: virtualised rows (@tanstack/react-virtual, like LogView),
// a sticky header, columns that size to their content and resize by drag
// (double-click the edge to fit again), a selected cell moved with the arrow
// keys, double-click or Enter to expand a long or JSON value, and a context
// menu that copies a cell, row, column, or everything as CSV or JSON.
// NULL is dimmed, numbers are right-aligned, everything is monospace.
import { Popover } from "@base-ui/react/popover";
import { useVirtualizer } from "@tanstack/react-virtual";
import { Braces, ClipboardCopy, Columns3, Copy, FileJson, Maximize2, Rows3, Sheet } from "lucide-react";
import { useRef, useState, type KeyboardEvent, type PointerEvent as ReactPointerEvent, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { JsonTree } from "./JsonTree";
import { autoWidths, cellDisplay, cellKind, cellText, columnText, expandable, isNumeric, parseJson, rowsToObjects, rowText, toCSV, toJSON } from "./logic";
import type { Column } from "./types";

export interface GridProps {
  columns: Column[];
  rows: unknown[][];
  /** Shows skeleton rows instead (first load). */
  loading?: boolean;
  /** Extra context-menu entries for a row, shown first. */
  rowMenu?: (row: number) => MenuEntry[];
  /** Click on a row (e.g. open a Redis key). */
  onRowClick?: (row: number) => void;
  /** Highlights a row as the open one. */
  activeRow?: number;
  /** Shown under the last row (Load more, the truncated notice). */
  footer?: ReactNode;
  empty?: ReactNode;
  label: string;
  /** Fixed height in px; otherwise size it with className (flex-1). */
  height?: number;
  className?: string;
}

type Cell = { r: number; c: number };

export function Grid({ columns, rows, loading, rowMenu, onRowClick, activeRow, footer, empty, label, height, className }: GridProps) {
  const rowH = useSetting("ui.data.row_height");
  const minW = useSetting("ui.data.column_min_width");
  const maxW = useSetting("ui.data.column_max_width");
  const nullText = useSetting("ui.data.null_text");
  const scroller = useRef<HTMLDivElement>(null);
  const [sel, setSel] = useState<Cell | null>(null);
  const [expand, setExpand] = useState<(Cell & { el: Element }) | null>(null);

  // Widths follow the columns; a new column set (another table) starts from auto widths again.
  const sig = columns.map((c) => c.name).join("\u0000");
  const [w, setW] = useState<{ sig: string; widths: number[]; sampled: number }>({ sig: "", widths: [], sampled: 0 });
  let widths = w.widths;
  if (w.sig !== sig || (w.sampled === 0 && rows.length > 0)) {
    widths = autoWidths(columns, rows, minW, maxW);
    setW({ sig, widths, sampled: rows.length });
    if (w.sig !== sig) setSel(null);
  }
  const numeric = columns.map((c, i) => isNumeric(c, rows, i));
  const total = widths.reduce((a, b) => a + b, 0);

  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({ count: rows.length, getScrollElement: () => scroller.current, estimateSize: () => rowH, overscan: 16 });

  const resize = (i: number, e: ReactPointerEvent) => {
    e.preventDefault();
    e.stopPropagation();
    const start = e.clientX;
    const from = widths[i]!;
    const el = e.currentTarget as HTMLElement;
    el.setPointerCapture(e.pointerId);
    const move = (ev: PointerEvent) => setW((s) => ({ ...s, widths: s.widths.map((x, j) => (j === i ? Math.max(minW, from + ev.clientX - start) : x)) }));
    const up = () => {
      el.removeEventListener("pointermove", move);
      el.removeEventListener("pointerup", up);
      el.removeEventListener("pointercancel", up);
    };
    el.addEventListener("pointermove", move);
    el.addEventListener("pointerup", up);
    el.addEventListener("pointercancel", up);
  };
  const fit = (i: number) => setW((s) => ({ ...s, widths: s.widths.map((x, j) => (j === i ? autoWidths([columns[i]!], rows.map((r) => [r[i]]), minW, Math.max(maxW, 640))[0]! : x)) }));

  const cellEl = (c: Cell) => scroller.current?.querySelector(`[data-cell="${c.r}:${c.c}"]`) ?? null;
  const open = (c: Cell) => {
    const el = cellEl(c);
    if (el) setExpand({ ...c, el });
  };

  const menu = (c: Cell): MenuEntry[] => {
    const col = columns[c.c]!;
    const val = rows[c.r]?.[c.c];
    return [
      ...(rowMenu?.(c.r) ?? []),
      ...(rowMenu ? [{ kind: "separator" } as MenuEntry] : []),
      { kind: "item", label: "Copy value", icon: Copy, shortcut: ["mod", "c"], onSelect: () => void copy(cellText(val), "value") },
      { kind: "item", label: "Copy row", icon: Rows3, onSelect: () => void copy(rowText(rows[c.r]!), "row") },
      { kind: "item", label: `Copy column “${col.name}”`, icon: Columns3, onSelect: () => void copy(columnText(rows, c.c), "column") },
      { kind: "item", label: "Copy column name", icon: ClipboardCopy, onSelect: () => void copy(col.name, "column name") },
      { kind: "separator" },
      { kind: "item", label: `Copy ${rows.length} rows as CSV`, icon: Sheet, onSelect: () => void copy(toCSV(columns, rows), "CSV") },
      { kind: "item", label: `Copy ${rows.length} rows as JSON`, icon: FileJson, onSelect: () => void copy(toJSON(columns, rows), "JSON") },
      { kind: "item", label: "Copy row as JSON", icon: Braces, onSelect: () => void copy(JSON.stringify(rowsToObjects(columns, [rows[c.r]!])[0], null, 2), "row") },
      { kind: "separator" },
      { kind: "item", label: "Expand value", icon: Maximize2, shortcut: ["enter"], onSelect: () => open(c) },
    ];
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (!rows.length) return;
    const cur = sel ?? { r: 0, c: 0 };
    const go = (r: number, c: number) => {
      const next = { r: Math.max(0, Math.min(rows.length - 1, r)), c: Math.max(0, Math.min(columns.length - 1, c)) };
      setSel(next);
      v.scrollToIndex(next.r, { align: "auto" });
      e.preventDefault();
    };
    if (e.key === "ArrowDown") go(cur.r + 1, cur.c);
    else if (e.key === "ArrowUp") go(cur.r - 1, cur.c);
    else if (e.key === "ArrowRight") go(cur.r, cur.c + 1);
    else if (e.key === "ArrowLeft") go(cur.r, cur.c - 1);
    else if (e.key === "PageDown") go(cur.r + 10, cur.c);
    else if (e.key === "PageUp") go(cur.r - 10, cur.c);
    else if (e.key === "Home" && (e.metaKey || e.ctrlKey)) go(0, cur.c);
    else if (e.key === "End" && (e.metaKey || e.ctrlKey)) go(rows.length - 1, cur.c);
    else if (sel && e.key === "Enter") {
      e.preventDefault();
      if (onRowClick && e.shiftKey === false && !expandable(rows[sel.r]?.[sel.c])) onRowClick(sel.r);
      else open(sel);
    } else if (sel && (e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "c" && !window.getSelection()?.toString()) {
      e.preventDefault();
      void copy(cellText(rows[sel.r]?.[sel.c]), "value");
    } else if (e.key === "Escape" && sel) {
      e.stopPropagation();
      setSel(null);
    }
  };

  const items = v.getVirtualItems();
  const showSkeleton = loading && !rows.length;

  return (
    <div className={cn("relative min-h-0", className)} style={height ? { height } : undefined}>
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- arrow keys move the selected cell */}
      <div
        ref={scroller}
        // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a grid must be focusable to move with the keyboard
        tabIndex={0}
        role="grid"
        aria-label={label}
        aria-rowcount={rows.length}
        onKeyDown={onKeyDown}
        className="h-full overflow-auto rounded-md bg-bg/60 font-mono text-[11px] shadow-[inset_0_0_0_1px_var(--color-line)] outline-none focus-visible:shadow-[inset_0_0_0_1px_var(--color-line-strong)]"
      >
        <div style={{ width: Math.max(total, 1) }} className="min-w-full">
          {/* header */}
          <div role="row" className="sticky top-0 z-10 flex bg-surface-2 shadow-[0_1px_0_var(--color-line)]" style={{ height: rowH + 2 }}>
            {columns.map((c, i) => (
              <div
                key={`${c.name}-${i}`}
                role="columnheader"
                title={c.type ? `${c.name} · ${c.type}` : c.name}
                className={cn("relative flex shrink-0 items-center gap-1.5 px-2 text-fg-muted select-none", numeric[i] && "justify-end")}
                style={{ width: widths[i] }}
              >
                <span className="truncate font-medium text-fg">{c.name}</span>
                {c.type && <span className="truncate text-[10px] text-fg-faint">{c.type}</span>}
                {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the drag handle; double-click fits the column */}
                <span
                  aria-hidden
                  onPointerDown={(e) => resize(i, e)}
                  onDoubleClick={() => fit(i)}
                  className="group absolute top-0 -right-[3px] z-10 h-full w-[7px] cursor-col-resize"
                >
                  <span className="absolute inset-y-1.5 left-[3px] w-px bg-line transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out group-hover:scale-y-110 group-hover:bg-accent group-active:bg-accent" />
                </span>
              </div>
            ))}
          </div>

          {showSkeleton ? (
            <div aria-hidden>
              {Array.from({ length: 8 }, (_, r) => (
                <div key={r} className="flex items-center" style={{ height: rowH }}>
                  {columns.length
                    ? columns.map((_c, i) => (
                        <div key={i} className="shrink-0 px-2" style={{ width: widths[i] }}>
                          <Skeleton className="h-3" />
                        </div>
                      ))
                    : [70, 40, 90].map((x, i) => (
                        <div key={i} className="px-2" style={{ width: `${x * 1.4}px` }}>
                          <Skeleton className="h-3" />
                        </div>
                      ))}
                </div>
              ))}
            </div>
          ) : rows.length ? (
            <div className="relative" style={{ height: v.getTotalSize() }}>
              {items.map((it) => {
                const row = rows[it.index]!;
                return (
                  <div
                    key={it.key}
                    role="row"
                    aria-rowindex={it.index + 1}
                    className={cn(
                      "absolute top-0 left-0 flex w-full",
                      it.index % 2 === 1 && "bg-white/[0.015]",
                      activeRow === it.index ? "bg-accent/12" : "hover:bg-white/[0.035]",
                    )}
                    style={{ transform: `translateY(${it.start}px)`, height: rowH }}
                  >
                    {columns.map((_col, c) => {
                      const val = row[c];
                      const kind = cellKind(val);
                      const selected = sel?.r === it.index && sel.c === c;
                      return (
                        // oxlint-disable-next-line jsx-a11y/click-events-have-key-events -- keyboard selection is on the grid (arrow keys)
                        <div
                          key={c}
                          role="gridcell"
                          tabIndex={-1}
                          aria-selected={selected}
                          data-cell={`${it.index}:${c}`}
                          onClick={() => {
                            setSel({ r: it.index, c });
                            onRowClick?.(it.index);
                          }}
                          onDoubleClick={() => open({ r: it.index, c })}
                          onContextMenu={(e) => {
                            setSel({ r: it.index, c });
                            openContextMenu(e, menu({ r: it.index, c }));
                          }}
                          className={cn(
                            "shrink-0 truncate px-2 tabular",
                            numeric[c] && "text-right",
                            kind === "null" ? "text-fg-faint italic" : kind === "json" ? "text-fg-muted" : kind === "bool" ? "text-ram" : "text-fg",
                            selected && "rounded-[3px] bg-accent/18 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent)]",
                          )}
                          style={{ width: widths[c], lineHeight: `${rowH}px` }}
                        >
                          {cellDisplay(val, nullText)}
                        </div>
                      );
                    })}
                  </div>
                );
              })}
            </div>
          ) : (
            (empty ?? null)
          )}
          {footer}
        </div>
      </div>

      <Popover.Root open={!!expand} onOpenChange={(o) => !o && setExpand(null)}>
        <Popover.Portal>
          <Popover.Positioner anchor={expand?.el} side="bottom" align="start" sideOffset={4} collisionPadding={12} className="z-50">
            <Popover.Popup className="flex max-h-[min(60vh,420px)] w-[min(460px,90vw)] origin-(--transform-origin) flex-col rounded-lg bg-overlay shadow-float backdrop-blur-xl transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-out outline-none data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-starting-style:scale-[0.96] data-starting-style:opacity-0">
              {expand && <Expanded column={columns[expand.c]!} value={rows[expand.r]?.[expand.c]} nullText={nullText} />}
            </Popover.Popup>
          </Popover.Positioner>
        </Popover.Portal>
      </Popover.Root>
    </div>
  );
}

function Expanded({ column, value, nullText }: { column: Column; value: unknown; nullText: string }) {
  const kind = cellKind(value);
  const json = kind === "json" ? value : kind === "string" ? parseJson(value as string) : undefined;
  return (
    <>
      <div className="flex h-9 shrink-0 items-center gap-2 border-b border-line px-3">
        <span className="truncate font-mono text-xs text-fg">{column.name}</span>
        {column.type && <span className="font-mono text-2xs text-fg-faint">{column.type}</span>}
        <span className="flex-1" />
        <button
          type="button"
          onClick={() => void copy(json !== undefined && kind === "string" ? JSON.stringify(json, null, 2) : cellText(value), "value")}
          className="flex h-6 items-center gap-1 rounded-xs px-1.5 text-xs text-fg-muted transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-white/[0.06] hover:text-fg active:scale-95"
        >
          <Copy size={12} /> Copy
        </button>
      </div>
      <div className="min-h-0 overflow-auto p-3">
        {json !== undefined ? (
          <JsonTree value={json} />
        ) : kind === "null" ? (
          <span className="font-mono text-xs text-fg-faint italic">{nullText}</span>
        ) : (
          <pre className="font-mono text-[11px] leading-[18px] break-all whitespace-pre-wrap text-fg">{String(value)}</pre>
        )}
      </div>
    </>
  );
}
