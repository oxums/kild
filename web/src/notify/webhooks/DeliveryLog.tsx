// The delivery log: filters (status, event type), a virtualised list that
// loads the next page near the end, live rows (new ones on top without moving
// what you're reading: the scroll position is anchored to the row in view and
// a pill offers to jump up), and rows that spring open into their detail. The
// virtualizer measures every row while it animates, so rows below follow the
// expanding one and nothing else on the page moves.
import { useQueryClient } from "@tanstack/react-query";
import { useVirtualizer } from "@tanstack/react-virtual";
import { ArrowUp, ChevronRight, FlaskConical, Inbox, ListFilter, RotateCw, SearchX, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { moveFocus } from "../parts";
import { DeliveryDetail } from "./DeliveryDetail";
import { outcomeLabel, STATUS_LABEL, STATUSES, type DeliveryFilter } from "./logic";
import { deliveryMenu, resendItems } from "./menus";
import { StatusChip, useNow } from "./parts";
import { errText, redeliver, useDeliveries, useEventTypes } from "./queries";
import { useHookSetting } from "./settings";
import type { DeliveryStatus, Webhook, WebhookDeliverySummary } from "./types";

const ROW_H = 40;

export function DeliveryLog({
  projectId,
  webhook,
  hooks,
  filter,
  onFilter,
  expanded,
  onExpand,
}: {
  projectId: string;
  webhook: Webhook | undefined;
  hooks: Webhook[];
  filter: DeliveryFilter;
  onFilter: (f: DeliveryFilter) => void;
  expanded: string | undefined;
  onExpand: (id: string | undefined) => void;
}) {
  const q = useDeliveries(projectId, webhook?.id ?? "", filter);
  const presets = useHookSetting("ui.webhooks.resend_presets");
  const items = useMemo(() => q.data?.pages.flatMap((p) => p.items) ?? [], [q.data]);
  const names = useMemo(() => new Map(hooks.map((h) => [h.id, h.name])), [hooks]);
  const types = useEventTypes().data;
  const filtered = !!filter.status || !!filter.eventType;

  return (
    <section aria-label="Deliveries" className="flex min-h-0 flex-1 flex-col">
      <div className="flex h-9 shrink-0 items-center gap-2">
        <h3 className="font-display text-[15px] text-fg">Deliveries</h3>
        <span className="flex h-5 items-center text-2xs text-fg-subtle">{q.isFetching && q.data ? <SpinnerScan size={14} /> : null}</span>
        <div className="ml-auto flex items-center gap-1.5">
          <Segmented<DeliveryStatus | "all">
            aria-label="Status"
            size="sm"
            value={filter.status ?? "all"}
            onChange={(v) => onFilter({ ...filter, status: v === "all" ? undefined : v })}
            items={[{ value: "all", label: "All" }, ...STATUSES.map((s) => ({ value: s, label: STATUS_LABEL[s] }))]}
          />
          <DropdownMenu
            align="end"
            trigger={
              <Button size="sm" variant={filter.eventType ? "secondary" : "ghost"} icon={ListFilter} className="max-w-48">
                <span className="truncate font-mono text-xs">{filter.eventType ?? "Event type"}</span>
              </Button>
            }
            entries={[
              { kind: "item", label: "Every event type", checked: !filter.eventType, onSelect: () => onFilter({ ...filter, eventType: undefined }) },
              { kind: "separator" },
              ...groupsOf(types ?? []).map(([group, list]) => ({
                kind: "submenu" as const,
                label: group,
                items: [
                  ...(list.length > 1 && list.every((t) => t.name.startsWith(`${list[0]!.name.split(".")[0]}.`))
                    ? [{ kind: "item" as const, label: `All of ${list[0]!.name.split(".")[0]}.*`, checked: filter.eventType === `${list[0]!.name.split(".")[0]}.*`, onSelect: () => onFilter({ ...filter, eventType: `${list[0]!.name.split(".")[0]}.*` }) }, { kind: "separator" as const }]
                    : []),
                  ...list.map((t) => ({ kind: "item" as const, label: t.name, checked: filter.eventType === t.name, onSelect: () => onFilter({ ...filter, eventType: t.name }) })),
                ],
              })),
            ]}
          />
          {webhook && (
            <DropdownMenu align="end" trigger={<Button size="sm" variant="ghost" icon={RotateCw}>Resend failed</Button>} entries={[{ kind: "label", label: "Failed deliveries since" }, ...resendItems(webhook, presets)]} />
          )}
        </div>
      </div>
      <div className="flex h-7 shrink-0 items-center gap-1.5">
        <AnimatePresence initial={false}>
          {filter.eventType && <FilterChip key="t" label={`type ${filter.eventType}`} onClear={() => onFilter({ ...filter, eventType: undefined })} />}
          {filter.status && <FilterChip key="s" label={`status ${filter.status}`} onClear={() => onFilter({ ...filter, status: undefined })} />}
        </AnimatePresence>
      </div>

      <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
        {q.error ? (
          <EmptyState icon={SearchX} title="Couldn't load deliveries" body={errText(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />
        ) : !q.data ? (
          <div className="flex flex-col" aria-busy aria-label="Loading deliveries">
            {Array.from({ length: 8 }, (_, i) => (
              <div key={i} className="flex h-10 items-center gap-3 border-b border-line px-3">
                <Skeleton className="h-5 w-[118px] rounded-full" />
                <Skeleton className="h-3.5 w-36" />
                <Skeleton className="ml-auto h-3.5 w-20" />
              </div>
            ))}
          </div>
        ) : !items.length && !q.hasNextPage ? (
          filtered ? (
            <EmptyState icon={SearchX} title="No deliveries match" body="Nothing with these filters yet. New ones appear here live." action={<Button size="sm" onClick={() => onFilter({})}>Clear filters</Button>} />
          ) : (
            <EmptyState icon={Inbox} title="No deliveries yet" body={webhook ? "Send a test to see one right away; real events arrive here live." : "Deliveries of every webhook of this project show up here live."} />
          )
        ) : (
          <>
            {expanded && !items.some((x) => x.id === expanded) && <Pinned id={expanded} onClose={() => onExpand(undefined)} />}
            <Rows items={items} names={names} showName={!webhook} expanded={expanded} onExpand={onExpand} onFilterType={(t) => onFilter({ ...filter, eventType: t })} q={q} />
          </>
        )}
      </div>
    </section>
  );
}

/** A delivery opened by link or health dot that isn't in the loaded pages (older, or filtered out). */
function Pinned({ id, onClose }: { id: string; onClose: () => void }) {
  const spring = useSpring("gentle");
  return (
    <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} transition={spring} className="max-h-[60%] shrink-0 overflow-y-auto border-b border-line-strong bg-tint/[0.02]">
      <div className="flex h-9 items-center gap-2 px-3 text-2xs text-fg-subtle">
        Opened from a link: <code className="font-mono text-fg-muted">{id}</code>
        <button type="button" aria-label="Close" onClick={onClose} className="ml-auto grid size-6 place-items-center rounded-xs outline-none k-ring hover:bg-tint/[0.06] hover:text-fg">
          <X size={12} />
        </button>
      </div>
      <div className="px-3 pb-4 pl-9">
        <DeliveryDetail id={id} />
      </div>
    </motion.div>
  );
}

function groupsOf<T extends { group: string }>(types: T[]): [string, T[]][] {
  const m = new Map<string, T[]>();
  for (const t of types) m.set(t.group, [...(m.get(t.group) ?? []), t]);
  return [...m];
}

function FilterChip({ label, onClear }: { label: string; onClear: () => void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.button
      type="button"
      layout="position"
      initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.9 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.9 }}
      transition={spring}
      onClick={onClear}
      className="inline-flex h-5 items-center gap-1 rounded-full bg-accent/14 pr-1 pl-2 font-mono text-2xs text-fg outline-none k-ring hover:bg-accent/20"
    >
      {label}
      <X size={11} aria-label="Remove filter" />
    </motion.button>
  );
}

type Q = ReturnType<typeof useDeliveries>;

function Rows({
  items,
  names,
  showName,
  expanded,
  onExpand,
  onFilterType,
  q,
}: {
  items: WebhookDeliverySummary[];
  names: Map<string, string>;
  showName: boolean;
  expanded: string | undefined;
  onExpand: (id: string | undefined) => void;
  onFilterType: (t: string) => void;
  q: Q;
}) {
  "use no memo"; // @tanstack/react-virtual returns a mutable instance the React Compiler must not memoise
  const qc = useQueryClient();
  const scroller = useRef<HTMLDivElement>(null);
  const now = useNow(30_000);
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({
    count: items.length + (q.hasNextPage ? 1 : 0),
    getScrollElement: () => scroller.current,
    estimateSize: (i) => (items[i]?.id === expanded ? 420 : ROW_H),
    getItemKey: (i) => items[i]?.id ?? "more",
    overscan: 8,
  });
  const virtual = v.getVirtualItems();

  // Next page when the loader row comes into view.
  const lastIndex = virtual.at(-1)?.index ?? 0;
  useEffect(() => {
    if (lastIndex >= items.length - 1 && q.hasNextPage && !q.isFetchingNextPage) void q.fetchNextPage();
  }, [lastIndex, items.length, q]);

  // Keep the row in view still when new rows arrive on top; count them for the pill.
  const anchor = useRef<{ id: string; delta: number } | null>(null);
  const [fresh, setFresh] = useState(0);
  const firstId = items[0]?.id;
  const prevFirst = useRef(firstId);
  const onScroll = () => {
    const el = scroller.current;
    if (!el) return;
    const top = v.getVirtualItems().find((x) => x.end > el.scrollTop);
    anchor.current = top && el.scrollTop > 4 ? { id: String(top.key), delta: top.start - el.scrollTop } : null;
    if (el.scrollTop <= 4) setFresh(0);
  };
  useLayoutEffect(() => {
    if (firstId === prevFirst.current) return;
    const before = prevFirst.current;
    prevFirst.current = firstId;
    const a = anchor.current;
    if (!a || !before) return;
    const i = items.findIndex((x) => x.id === a.id);
    const added = items.findIndex((x) => x.id === before);
    if (i < 0 || added <= 0) return;
    setFresh((n) => n + added);
    // The new rows above pushed the anchor down by their height; put it back where it was.
    const start = v.measurementsCache[i]?.start ?? i * ROW_H;
    v.scrollToOffset(start - a.delta);
  }, [firstId, items, v]);

  // A delivery opened from elsewhere (a health dot): bring it into view.
  const lastScrolled = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (!expanded || lastScrolled.current === expanded) return;
    const i = items.findIndex((x) => x.id === expanded);
    if (i >= 0) {
      lastScrolled.current = expanded;
      v.scrollToIndex(i, { align: "start" });
    }
  }, [expanded, items, v]);
  // Rows toggled in the list are already in view: never scroll for them.
  const toggle = (id: string) => {
    lastScrolled.current = id;
    onExpand(expanded === id ? undefined : id);
  };

  const keys = (e: KeyboardEvent<HTMLElement>, d: WebhookDeliverySummary) => {
    if (moveFocus(scroller.current, e.key)) return e.preventDefault();
    if (e.key === "Enter" || e.key === " ") toggle(d.id);
    else if (e.key.toLowerCase() === "r") void redeliver(qc, d.id);
    else if (e.key === "Escape" && expanded) onExpand(undefined);
    else return;
    e.preventDefault();
  };

  return (
    <>
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select */}
      <div ref={scroller} onScroll={onScroll} role="listbox" aria-label="Deliveries" className="min-h-0 flex-1 overflow-y-auto overscroll-contain [overflow-anchor:none]">
        <div className="relative w-full" style={{ height: v.getTotalSize() }}>
          {virtual.map((row) => {
            const d = items[row.index];
            return (
              <div key={row.key} data-index={row.index} ref={v.measureElement} className="absolute top-0 left-0 w-full" style={{ transform: `translateY(${row.start}px)` }}>
                {d ? (
                  <Row d={d} name={showName ? names.get(d.webhookId) ?? "Deleted webhook" : undefined} open={d.id === expanded} now={now} onToggle={() => toggle(d.id)} onKeyDown={(e) => keys(e, d)} onMenu={(e) => openContextMenu(e, deliveryMenu(qc, d, { filterType: onFilterType, toggle: () => toggle(d.id), expanded: d.id === expanded }))} />
                ) : (
                  <div className="flex h-10 items-center justify-center gap-2 text-2xs text-fg-subtle">
                    <SpinnerScan size={14} /> Loading older deliveries…
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </div>
      <AnimatePresence>
        {fresh > 0 && (
          <motion.button
            type="button"
            initial={{ opacity: 0, y: -8, scale: 0.95 }}
            animate={{ opacity: 1, y: 0, scale: 1 }}
            exit={{ opacity: 0, y: -8, scale: 0.95 }}
            transition={{ type: "spring", duration: 0.4, bounce: 0.3 }}
            onClick={() => {
              v.scrollToOffset(0, { behavior: "smooth" });
              setFresh(0);
            }}
            className="absolute top-2 left-1/2 z-10 inline-flex h-7 -translate-x-1/2 items-center gap-1 rounded-full bg-accent px-3 text-xs font-medium text-on-accent shadow-pop outline-none k-ring active:scale-[0.97]"
          >
            <ArrowUp size={12} /> {fresh} new
          </motion.button>
        )}
      </AnimatePresence>
    </>
  );
}

function Row({
  d,
  name,
  open,
  now,
  onToggle,
  onKeyDown,
  onMenu,
}: {
  d: WebhookDeliverySummary;
  name?: string;
  open: boolean;
  now: number;
  onToggle: () => void;
  onKeyDown: (e: KeyboardEvent<HTMLElement>) => void;
  onMenu: (e: React.MouseEvent) => void;
}) {
  const spring = useSpring("gentle");
  const reduce = useReduce();
  return (
    <div className={cn("border-b border-line transition-colors duration-[calc(160ms*var(--k-dur,1))]", open && "bg-tint/[0.02]")}>
      <div
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a rich row in an ARIA listbox
        role="option"
        tabIndex={0}
        aria-selected={open}
        onClick={onToggle}
        onKeyDown={onKeyDown}
        onContextMenu={onMenu}
        className={cn(
          "flex h-10 cursor-default items-center gap-3 px-3 outline-none select-none",
          "transition-[background-color] duration-[calc(120ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.03]",
          "focus-visible:shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_60%,transparent)]",
        )}
      >
        <ChevronRight aria-hidden size={13} className={cn("-mr-1 shrink-0 text-fg-subtle transition-transform duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)]", open && "rotate-90")} />
        <StatusChip status={d.status} nextAttemptAt={d.nextAttemptAt} />
        <span className="flex min-w-0 flex-1 items-center gap-2">
          <span className="truncate font-mono text-xs text-fg">{d.eventType}</span>
          {d.test && (
            <span className="inline-flex h-4 shrink-0 items-center gap-0.5 rounded-full bg-tint/[0.06] px-1.5 text-2xs text-fg-muted">
              <FlaskConical size={9} /> test
            </span>
          )}
          {name && <span className="truncate text-2xs text-fg-subtle">→ {name}</span>}
        </span>
        <span className={cn("w-28 shrink-0 text-right font-mono text-2xs tabular-nums", d.status === "failed" ? "text-danger" : "text-fg-muted")} title={d.error}>
          {outcomeLabel(d)}
        </span>
        <span className="w-10 shrink-0 text-right font-mono text-2xs text-fg-subtle tabular-nums" title={`${d.attempts} attempt${d.attempts === 1 ? "" : "s"}`}>
          {d.attempts > 1 ? `×${d.attempts}` : ""}
        </span>
        <time dateTime={d.createdAt} title={new Date(d.createdAt).toLocaleString()} className="w-16 shrink-0 text-right font-mono text-2xs text-fg-subtle tabular-nums">
          {ago(d.createdAt, now)}
        </time>
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0, transition: { duration: 0.18, ease: [0.23, 1, 0.32, 1] } }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="px-3 pt-1 pb-4 pl-9">
              <DeliveryDetail id={d.id} />
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
