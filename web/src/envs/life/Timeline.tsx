/* oxlint-disable jsx-a11y/prefer-tag-over-role -- an ARIA listbox: <select>/<option> cannot hold rich rows */
// Moments by day, newest first: the revisions of an environment, or its points.
// ↑ ↓ goes from one to the next and shows it; the menu opens with a right-click
// or Shift+F10.
import { Fragment, useEffect, useId, type KeyboardEvent, type MouseEvent, type ReactNode, type RefObject } from "react";
import { cn } from "@/lib/cn";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";

const dayFmt = new Intl.DateTimeFormat(undefined, { weekday: "long", month: "short", day: "numeric" });
const yearFmt = new Intl.DateTimeFormat(undefined, { year: "numeric", month: "short", day: "numeric" });
const dayOf = (at: string) => (new Date(at).getFullYear() === new Date().getFullYear() ? dayFmt : yearFmt).format(new Date(at));
/** As the band above it writes a time. */
const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });

export interface Entry {
  key: string;
  at: string;
  title: string;
  /** After its time. */
  sub?: string;
  /** Before its time. */
  tag?: string;
  /** The colour of its dot. */
  dot?: string;
  extra?: ReactNode;
}

export function Timeline({
  ref,
  label,
  entries,
  active,
  onSelect,
  menu,
  loading,
  empty,
  more,
}: {
  ref: RefObject<HTMLDivElement | null>;
  label: string;
  entries: Entry[];
  active: string | undefined;
  onSelect(key: string): void;
  menu(key: string): MenuEntry[];
  loading: boolean;
  empty?: ReactNode;
  more?: ReactNode;
}) {
  const id = useId();
  const row = () => ref.current?.querySelector('[aria-selected="true"]');
  useEffect(() => {
    ref.current?.querySelector('[aria-selected="true"]')?.scrollIntoView?.({ block: "nearest" });
  }, [ref, active]);

  const onKeyDown = (e: KeyboardEvent) => {
    const i = entries.findIndex((x) => x.key === active);
    const to = { ArrowDown: entries[i + 1], ArrowUp: entries[Math.max(0, i - 1)], Home: entries[0], End: entries.at(-1) }[e.key];
    if (!to || e.target !== e.currentTarget) return;
    e.preventDefault();
    if (to.key !== active) onSelect(to.key);
  };
  // From the keyboard the list itself is asked: that is the row that is chosen.
  const onListMenu = (e: MouseEvent) => {
    if (e.target !== e.currentTarget || !active) return;
    e.preventDefault();
    openContextMenu({ clientX: 0, clientY: 0, currentTarget: row() }, () => menu(active));
  };

  return (
    <div
      ref={ref}
      role="listbox"
      aria-label={label}
      aria-activedescendant={active && entries.some((x) => x.key === active) ? `${id}-${active}` : undefined}
      tabIndex={0}
      onKeyDown={onKeyDown}
      onContextMenu={onListMenu}
      className="k-ring -ml-1 flex min-h-0 flex-1 flex-col overflow-y-auto rounded-md pr-1"
    >
      {loading && Array.from({ length: 6 }, (_, i) => <Skeleton key={i} className="mb-1 h-11 shrink-0" />)}
      {!loading && !entries.length && empty}
      {entries.map((it, i) => {
        const day = dayOf(it.at);
        const on = it.key === active;
        return (
          <Fragment key={it.key}>
            {(i === 0 || dayOf(entries[i - 1]!.at) !== day) && <div className="sticky top-0 z-10 bg-surface px-2 pt-2 pb-1 text-2xs font-medium text-fg-subtle">{day}</div>}
            {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events -- the listbox handles keys */}
            <div
              role="option"
              id={`${id}-${it.key}`}
              tabIndex={-1}
              aria-selected={on}
              onClick={() => onSelect(it.key)}
              onContextMenu={(e) => openContextMenu(e, () => menu(it.key))}
              className={cn("relative ml-3 scroll-mt-8 cursor-default rounded-sm border-l border-line py-1.5 pr-2 pl-3 transition-[background-color] duration-[calc(120ms*var(--k-dur,1))] ease-out", on ? "bg-accent/12" : "hover:bg-surface-2/70")}
            >
              <span
                aria-hidden
                className={cn(
                  "absolute top-3 -left-[4.5px] size-2 rounded-full ring-2 ring-surface transition-[scale,background-color] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)]",
                  on ? "scale-125 bg-accent" : (it.dot ?? "bg-line-strong"),
                )}
              />
              <div className="flex h-5 items-center gap-1.5">
                <span className="min-w-0 truncate text-fg">{it.title}</span>
                {it.extra}
              </div>
              <div className="truncate text-2xs text-fg-subtle tabular">{[it.tag, timeFmt.format(new Date(it.at)), it.sub].filter(Boolean).join(" · ")}</div>
            </div>
          </Fragment>
        );
      })}
      {more}
    </div>
  );
}
