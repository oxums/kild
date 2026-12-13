// The full inbox: All / Unread, a severity floor, days, infinite scroll, and
// multi-select with bulk actions.
//
// Keys (Linear's and GitHub's inbox): j/k or ↑/↓ move, Shift+j/k extend the
// selection, x selects, e marks read/unread, # / Delete / Backspace delete,
// o / Enter open, Shift+Backspace clears read ones, ⌘A selects all loaded, Esc
// clears the selection. Click opens; ⌘/Ctrl-click toggles one; Shift-click
// selects a range (Finder).
import { useQueryClient } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import { Check, CheckCheck, CircleDot, ListChecks, RotateCw, Trash2, X } from "lucide-react";
import { useEffect, useEffectEvent, useRef, useState, type MouseEvent } from "react";
import { cn } from "@/lib/cn";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Kbd } from "@/ui/kbd";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Spinner } from "@/ui/spinners";
import { CaughtUp } from "./InboxBell";
import { openItem } from "./live";
import { atLeast, groupByDay, rangeIds } from "./logic";
import { itemMenu, NotificationRow, useNow } from "./parts";
import { clearRead, markAllRead, markRead, removeNotifications, useInbox, useUnread } from "./queries";
import type { InboxItem, Severity } from "./types";

type Show = "all" | "unread";

const typing = (t: EventTarget | null) => {
  const el = t as HTMLElement | null;
  return !!el && (el.isContentEditable || el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.tagName === "SELECT");
};
/** A dialog, menu or popover has the keyboard: page keys stay out of its way. */
const overlayOpen = () => !!document.querySelector("[role=dialog],[role=alertdialog],[role=menu]");

export function Inbox() {
  const qc = useQueryClient();
  const router = useRouter();
  const [show, setShow] = useState<Show>("all");
  const [floor, setFloor] = useState<Severity>("info");
  const inbox = useInbox(show === "unread");
  const unread = useUnread().data?.unread ?? 0;
  const now = useNow();
  const all = inbox.data?.pages.flatMap((p) => p.items) ?? [];
  const items = all.filter((x) => atLeast(x.severity, floor));
  const ids = items.map((x) => x.id);
  const groups = groupByDay(items, now);

  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [active, setActive] = useState<string | null>(null);
  const anchor = useRef<string | null>(null);
  const rows = useRef(new Map<string, HTMLDivElement>());
  // Selection only holds rows that are still listed (a delete or a filter drops the rest).
  const sel = new Set([...selected].filter((id) => ids.includes(id)));
  const targets = sel.size ? [...sel] : active && ids.includes(active) ? [active] : [];
  const byId = (id: string) => items.find((x) => x.id === id);
  const push = (p: string) => router.history.push(p);

  const focusRow = (id: string) => {
    setActive(id);
    const el = rows.current.get(id);
    el?.focus({ preventScroll: true });
    el?.scrollIntoView({ block: "nearest" });
  };

  const toggleRead = () => {
    const list = targets.map(byId).filter(Boolean) as InboxItem[];
    if (!list.length) return;
    // Mixed: mark all read first (Gmail); all read: mark unread.
    const read = list.some((x) => !x.read);
    void markRead(qc, list.map((x) => x.id), read);
  };
  const del = () => {
    if (!targets.length) return;
    const next = ids.find((id, i) => i > ids.indexOf(targets.at(-1)!) && !targets.includes(id)) ?? ids.findLast((id) => !targets.includes(id));
    void removeNotifications(qc, targets).then(() => {
      setSelected(new Set());
      if (next) setActive(next);
    });
  };

  // Page keys; an effect event, so the listener is added once and always sees the latest state.
  const onKey = (e: KeyboardEvent) => {
    if (e.defaultPrevented || typing(e.target) || overlayOpen() || e.altKey) return;
    const mod = e.metaKey || e.ctrlKey;
    const i = active ? ids.indexOf(active) : -1;
    const step = (d: 1 | -1) => {
      const id = ids[Math.max(0, Math.min(ids.length - 1, i < 0 ? 0 : i + d))];
      if (!id) return;
      if (e.shiftKey) {
        anchor.current ??= active ?? id;
        setSelected(new Set(rangeIds(ids, anchor.current, id)));
      } else anchor.current = id;
      focusRow(id);
    };
    const k = e.key;
    if (!mod && (k === "j" || k === "J" || k === "ArrowDown")) step(1);
    else if (!mod && (k === "k" || k === "K" || k === "ArrowUp")) step(-1);
    else if (!mod && k === "x" && active) {
      setSelected((s) => {
        const n = new Set(s);
        if (n.has(active)) n.delete(active);
        else n.add(active);
        return n;
      });
      anchor.current = active;
    } else if (!mod && k === "e") toggleRead();
    else if (k === "Backspace" && e.shiftKey) void clearRead(qc);
    else if (!mod && (k === "#" || k === "Delete" || k === "Backspace")) del();
    else if (!mod && (k === "o" || k === "Enter") && active && byId(active)) openItem(qc, byId(active)!, push);
    else if (mod && k === "a") setSelected(new Set(ids));
    else if (k === "Escape" && sel.size) setSelected(new Set());
    else return;
    e.preventDefault();
  };
  const onKeyEvent = useEffectEvent(onKey);
  useEffect(() => {
    const on = (e: KeyboardEvent) => onKeyEvent(e);
    window.addEventListener("keydown", on);
    return () => window.removeEventListener("keydown", on);
  }, []);

  // Infinite scroll: a sentinel under the list asks for the next page as it nears the viewport.
  const sentinel = useRef<HTMLDivElement>(null);
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = inbox;
  useEffect(() => {
    const el = sentinel.current;
    if (!el || !hasNextPage) return;
    const io = new IntersectionObserver((es) => es[0]?.isIntersecting && !isFetchingNextPage && void fetchNextPage(), { rootMargin: "300px" });
    io.observe(el);
    return () => io.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  const click = (it: InboxItem, e: MouseEvent) => {
    if (e.shiftKey) {
      setSelected(new Set(rangeIds(ids, anchor.current ?? active ?? it.id, it.id)));
      setActive(it.id);
      return;
    }
    anchor.current = it.id;
    setActive(it.id);
    if (e.metaKey || e.ctrlKey) {
      setSelected((s) => {
        const n = new Set(s);
        if (n.has(it.id)) n.delete(it.id);
        else n.add(it.id);
        return n;
      });
      return;
    }
    if (sel.size) return setSelected(new Set([it.id]));
    if (it.link) openItem(qc, it, push);
    else if (!it.read) void markRead(qc, [it.id]);
  };

  const menuFor = (it: InboxItem) => {
    if (sel.size > 1 && sel.has(it.id)) {
      const list = [...sel];
      return [
        { kind: "label" as const, label: `${list.length} selected` },
        { kind: "item" as const, label: "Mark read", icon: Check, shortcut: ["e"], onSelect: () => void markRead(qc, list, true) },
        { kind: "item" as const, label: "Mark unread", icon: CircleDot, onSelect: () => void markRead(qc, list, false) },
        { kind: "separator" as const },
        { kind: "item" as const, label: `Delete ${list.length}…`, icon: Trash2, danger: true, shortcut: ["delete"], onSelect: del },
      ];
    }
    return itemMenu(qc, it, push, [
      {
        kind: "item",
        label: sel.has(it.id) ? "Deselect" : "Select",
        icon: ListChecks,
        shortcut: ["x"],
        onSelect: () => setSelected((s) => new Set(s.has(it.id) ? [...s].filter((x) => x !== it.id) : [...s, it.id])),
      },
    ]);
  };

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex h-9 shrink-0 items-center gap-2 pb-2">
        <Segmented<Show>
          size="sm"
          aria-label="Which notifications"
          value={show}
          onChange={(v) => {
            setShow(v);
            setSelected(new Set());
          }}
          items={[
            { value: "all", label: "All" },
            { value: "unread", label: "Unread" },
          ]}
        />
        <Segmented<Severity>
          size="sm"
          aria-label="Lowest severity shown"
          value={floor}
          onChange={setFloor}
          items={[
            { value: "info", label: "Any", title: "Every severity" },
            { value: "warning", label: "Warning+", title: "Warnings and critical" },
            { value: "critical", label: "Critical", title: "Critical only" },
          ]}
        />
        <div className="flex-1" />
        {/* Both toolbars share one cell and crossfade, so selecting never shifts anything. */}
        <div className="grid items-center justify-items-end [&>*]:col-start-1 [&>*]:row-start-1">
          <div className={cn("flex items-center gap-1 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out", sel.size ? "pointer-events-none translate-y-1 opacity-0" : "opacity-100")} inert={!!sel.size}>
            <Button size="xs" variant="ghost" icon={CheckCheck} disabled={!unread} onClick={() => markAllRead(qc)}>
              Mark all read
            </Button>
            <Button size="xs" variant="ghost" icon={Trash2} onClick={() => clearRead(qc)} title="Delete every read notification (Shift+Backspace)">
              Clear read
            </Button>
          </div>
          <div className={cn("flex items-center gap-1 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out", sel.size ? "opacity-100" : "pointer-events-none -translate-y-1 opacity-0")} inert={!sel.size}>
            <span className="mr-1 text-xs text-fg-muted tabular-nums">{sel.size} selected</span>
            <IconButton label="Mark read" shortcut={["e"]} icon={Check} size="icon-sm" onClick={() => markRead(qc, [...sel], true)} />
            <IconButton label="Mark unread" icon={CircleDot} size="icon-sm" onClick={() => markRead(qc, [...sel], false)} />
            <IconButton label="Delete" shortcut={["delete"]} icon={Trash2} size="icon-sm" onClick={del} />
            <IconButton label="Clear selection" shortcut={["esc"]} icon={X} size="icon-sm" onClick={() => setSelected(new Set())} />
          </div>
        </div>
      </div>

      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select */}
      <div role="listbox" tabIndex={-1} aria-label="Notifications" aria-multiselectable className="min-h-0 flex-1 overflow-y-auto rounded-lg bg-surface/60 p-1.5 shadow-[0_0_0_1px_var(--color-line)]">
        {inbox.isPending ? (
          <InboxSkeleton />
        ) : inbox.isError ? (
          <div className="flex flex-col items-center gap-2 px-6 py-12 text-center text-[13px]">
            <div className="font-display text-[15px] text-fg">Couldn't load your notifications</div>
            <div className="max-w-96 text-pretty text-fg-muted">{inbox.error instanceof Error ? [inbox.error.message, (inbox.error as { detail?: string }).detail].filter(Boolean).join(". ") : String(inbox.error)}</div>
            <Button size="sm" icon={RotateCw} onClick={() => inbox.refetch()}>
              Try again
            </Button>
          </div>
        ) : items.length === 0 && !hasNextPage ? (
          <CaughtUp body={show === "unread" || floor !== "info" ? "Nothing matches these filters." : undefined} />
        ) : (
          groups.map((g) => (
            <section key={g.key} aria-label={g.label}>
              <h3 className="sticky top-0 z-10 -mx-1.5 -mt-1.5 bg-surface/95 px-4 pt-3 pb-1 text-2xs font-medium tracking-wide text-fg-subtle uppercase backdrop-blur">{g.label}</h3>
              {g.items.map((it) => (
                <NotificationRow
                  key={it.id}
                  item={it}
                  now={now}
                  active={active === it.id}
                  selected={sel.has(it.id)}
                  rowRef={(el) => {
                    if (el) rows.current.set(it.id, el);
                    else rows.current.delete(it.id);
                  }}
                  onPointerDown={(e) => e.shiftKey && e.preventDefault() /* no text selection on shift-click */}
                  onOpen={(e) => (e.type === "keydown" ? undefined : click(it, e as MouseEvent))}
                  onContextMenu={(e) => {
                    setActive(it.id);
                    openContextMenu(e, menuFor(it));
                  }}
                  actions={
                    <>
                      <IconButton
                        label={it.read ? "Mark unread" : "Mark read"}
                        shortcut={["e"]}
                        icon={it.read ? CircleDot : Check}
                        size="icon-sm"
                        className="size-6"
                        onClick={(e) => {
                          e.stopPropagation();
                          void markRead(qc, [it.id], !it.read);
                        }}
                      />
                      <IconButton
                        label="Delete"
                        shortcut={["delete"]}
                        icon={Trash2}
                        size="icon-sm"
                        className="size-6"
                        onClick={(e) => {
                          e.stopPropagation();
                          void removeNotifications(qc, [it.id]);
                        }}
                      />
                    </>
                  }
                />
              ))}
            </section>
          ))
        )}
        {/* Always reserved: the next page's spinner never pushes the list. */}
        <div ref={sentinel} className="flex h-10 items-center justify-center gap-2 text-xs text-fg-subtle">
          {isFetchingNextPage && (
            <>
              <Spinner kind="fill" size={13} /> Loading older notifications…
            </>
          )}
        </div>
      </div>
      <div className="flex h-9 shrink-0 items-center gap-3 text-2xs text-fg-subtle">
        <span className="flex items-center gap-1">
          <Kbd keys={["j"]} /> <Kbd keys={["k"]} /> move
        </span>
        <span className="flex items-center gap-1">
          <Kbd keys={["x"]} /> select
        </span>
        <span className="flex items-center gap-1">
          <Kbd keys={["e"]} /> read
        </span>
        <span className="flex items-center gap-1">
          <Kbd keys={["o"]} /> open
        </span>
        <span className="flex items-center gap-1">
          <Kbd keys={["#"]} /> delete
        </span>
        <span className="ml-auto">Right-click a notification for more</span>
      </div>
    </div>
  );
}

function InboxSkeleton() {
  return (
    <div aria-busy aria-label="Loading notifications">
      <Skeleton className="mx-2.5 mt-1.5 mb-2 h-3 w-16" />
      {[0, 1, 2, 3, 4, 5].map((i) => (
        <div key={i} className="flex gap-2.5 py-2 pr-2 pl-4">
          <Skeleton className="size-6 rounded-xs" />
          <div className="flex-1 space-y-1.5 pt-0.5">
            <Skeleton className="h-3.5 w-2/5" />
            <Skeleton className="h-3 w-4/5" />
          </div>
        </div>
      ))}
    </div>
  );
}
