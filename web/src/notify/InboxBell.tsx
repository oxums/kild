// The top-bar bell: unread badge and a popover with the latest notifications.
//
// Research behind it:
// - Courier, "In-app notification center design" and "Notification center best
//   practices" (courier.com): a reliable Mark all read (with undo), opening the
//   panel never silently marks everything read, a link to the full inbox.
// - Smashing Magazine, "Design Guidelines For Better Notifications UX" (2025):
//   group by time, severity readable at a glance, short copy that says what to do.
// - GitHub's `g n` and Linear's inbox (j/k, Backspace): keyboard first.
// - Emil Kowalski: popovers scale from their trigger (transform-origin), the
//   count rolls with a spring, nothing animates on keyboard-only repeats.
import { Popover } from "@base-ui/react/popover";
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate, useRouter } from "@tanstack/react-router";
import { Bell, CheckCheck, PartyPopper, RotateCw, Settings2 } from "lucide-react";
import { AnimatePresence, motion, useAnimationControls } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { useShortcuts } from "@/actions/registry";
import { useAppContext } from "@/app/context";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Kbd } from "@/ui/kbd";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { openItem, useNotifyLive } from "./live";
import { groupByDay, unreadLabel } from "./logic";
import { itemMenu, moveFocus, NotificationRow, setBellOpen, UnreadBadge, useBellOpen, useNow } from "./parts";
import { markAllRead, markRead, useInbox, useUnread } from "./queries";

// Controlled popover: Base UI needs the trigger's id to anchor to it (Shift+N opens it without a click).
const BELL_ID = "kild-inbox-bell";

const popupClass = cn(
  "origin-(--transform-origin) flex w-[380px] flex-col overflow-hidden rounded-lg bg-overlay shadow-float outline-none backdrop-blur-xl",
  // Grows out of the bell and shrinks back into it, like a macOS app opening (ui.motion.app_open_scale).
  "transition-[opacity,scale,filter] duration-[calc(380ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.25,0.64,1)]",
  "data-starting-style:scale-(--k-open-scale) data-starting-style:opacity-0 data-starting-style:blur-[6px] data-ending-style:scale-(--k-open-scale) data-ending-style:opacity-0 data-ending-style:blur-[4px] data-ending-style:duration-[calc(200ms*var(--k-dur,1))] data-ending-style:ease-in",
);

export function InboxBell() {
  useNotifyLive();
  const open = useBellOpen();
  // The Notifications page is where the bell leads, so the bell is the "you are here" mark there.
  const here = useAppContext().view === "notifications";
  const unread = useUnread().data?.unread ?? 0;
  const [warm, setWarm] = useState(false);
  const keys = useShortcuts("notify.bell");

  // A wiggle when the count goes up (a new notification), not on reads.
  const bell = useAnimationControls();
  const reduce = useReduce();
  const last = useRef(unread);
  useEffect(() => {
    if (unread > last.current && !reduce) void bell.start({ rotate: [0, 14, -12, 8, -4, 0], transition: { duration: 0.6, ease: "easeOut" } });
    last.current = unread;
  }, [unread, reduce, bell]);

  const label = unread ? `Notifications, ${unreadLabel(unread)} unread` : "Notifications";
  return (
    <Popover.Root open={open} onOpenChange={(o) => setBellOpen(o)} triggerId={BELL_ID}>
      <Tip content={open ? undefined : "Notifications"} shortcut={open ? undefined : keys} side="bottom">
        <span className="grid">
        <Popover.Trigger
          id={BELL_ID}
          aria-label={label}
          onPointerEnter={() => setWarm(true)}
          onFocus={() => setWarm(true)}
          className={cn(
            "relative grid size-9 shrink-0 place-items-center rounded-full text-fg-muted outline-none k-ring",
            "transition-[background-color,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.94]",
            "hover:bg-tint/[0.06] hover:text-fg data-popup-open:bg-tint/[0.08] data-popup-open:text-fg",
            here && "bg-surface-3 text-fg shadow-[0_1px_0_#ffffff0d_inset]",
          )}
          aria-current={here ? "page" : undefined}
        >
          <motion.span animate={bell} style={{ originY: 0.15 }} className="grid place-items-center">
            <Bell size={17} strokeWidth={1.9} aria-hidden />
          </motion.span>
          <UnreadBadge count={unread} />
        </Popover.Trigger>
        </span>
      </Tip>
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="end" sideOffset={8} collisionPadding={12} className="z-50">
          <Popover.Popup className={popupClass}>
            <BellPanel enabled={open || warm} unread={unread} />
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

function BellPanel({ enabled, unread }: { enabled: boolean; unread: number }) {
  const qc = useQueryClient();
  const router = useRouter();
  const navigate = useNavigate();
  const size = useSetting("ui.notify.bell_size");
  // Unread only: read ones live on the Notifications page. A row read here stays in the cache as read, so filter too.
  const inbox = useInbox(true, enabled);
  const now = useNow();
  const spring = useSpring("snappy");
  const list = useRef<HTMLDivElement>(null);
  const items = (inbox.data?.pages.flatMap((p) => p.items) ?? []).filter((x) => !x.read).slice(0, size);
  const groups = groupByDay(items, now);
  const push = (p: string) => {
    setBellOpen(false);
    router.history.push(p);
  };
  const go = (to: "/notifications", tab?: "settings") => {
    setBellOpen(false);
    void navigate({ to, search: { tab } });
  };

  // Focus the first row once the rows arrive, so arrows and Enter work at once.
  const focused = useRef(false);
  const hasRows = items.length > 0;
  useEffect(() => {
    if (focused.current || !hasRows) return;
    focused.current = true;
    list.current?.querySelector<HTMLElement>("[role=option]")?.focus({ preventScroll: true });
  }, [hasRows]);

  return (
    <>
      <div className="flex h-11 shrink-0 items-center gap-1 border-b border-line pr-2 pl-4">
        <div className="font-display text-[15px] text-fg">Notifications</div>
        <div className="flex-1" />
        <Button size="xs" variant="ghost" icon={CheckCheck} disabled={!unread} onClick={() => markAllRead(qc)}>
          Mark all read
        </Button>
        <IconButton label="Notification settings" icon={Settings2} size="icon-sm" tipSide="bottom" onClick={() => go("/notifications", "settings")} />
      </div>
      <div
        ref={list}
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select
        role="listbox"
        tabIndex={-1}
        aria-label="Latest notifications"
        className="max-h-[min(460px,calc(100vh-180px))] min-h-[132px] overflow-y-auto overscroll-contain p-1.5"
        onKeyDown={(e) => {
          if (moveFocus(list.current, e.key)) return e.preventDefault();
          const id = (document.activeElement as HTMLElement | null)?.dataset.id;
          const item = id && items.find((x) => x.id === id);
          if (item && e.key === "e") {
            e.preventDefault();
            // The row leaves the list, so hand focus to its neighbour first.
            if (!moveFocus(list.current, "ArrowDown") || document.activeElement?.getAttribute("data-id") === item.id) moveFocus(list.current, "ArrowUp");
            void markRead(qc, [item.id], !item.read);
          }
        }}
      >
        {inbox.isPending ? (
          <BellSkeleton />
        ) : inbox.isError ? (
          <div className="flex flex-col items-center gap-2 px-6 py-8 text-center text-[13px]">
            <div className="text-fg">Couldn't load notifications</div>
            <div className="text-xs text-pretty text-fg-subtle">{inbox.error instanceof Error ? inbox.error.message : String(inbox.error)}</div>
            <Button size="xs" icon={RotateCw} onClick={() => inbox.refetch()}>
              Try again
            </Button>
          </div>
        ) : items.length === 0 ? (
          <CaughtUp />
        ) : (
          <AnimatePresence initial={false}>
            {groups.map((g) => (
              <motion.section key={g.key} aria-label={g.label} exit={{ opacity: 0, height: 0 }} transition={spring} className="overflow-hidden">
                <h3 className="sticky top-0 z-10 -mx-1.5 bg-overlay px-4 pt-2 pb-1 text-2xs font-medium tracking-wide text-fg-subtle uppercase backdrop-blur-xl">{g.label}</h3>
                <AnimatePresence initial={false}>
                  {g.items.map((it) => (
                    <motion.div key={it.id} exit={{ opacity: 0, height: 0 }} transition={spring} className="overflow-hidden">
                      <NotificationRow
                        item={it}
                        now={now}
                        onOpen={() => (it.link ? openItem(qc, it, push) : void markRead(qc, [it.id]))}
                        onContextMenu={(e) => openContextMenu(e, itemMenu(qc, it, push))}
                      />
                    </motion.div>
                  ))}
                </AnimatePresence>
              </motion.section>
            ))}
          </AnimatePresence>
        )}
      </div>
      <div className="flex h-10 shrink-0 items-center justify-between border-t border-line bg-canvas/40 pr-2 pl-4 text-2xs text-fg-subtle">
        <span className="flex items-center gap-1.5">
          <Kbd keys={["↑"]} />
          <Kbd keys={["↓"]} /> move <Kbd keys={["enter"]} /> open <Kbd keys={["e"]} /> read
        </span>
        <Button size="xs" variant="ghost" onClick={() => go("/notifications")}>
          View all
        </Button>
      </div>
    </>
  );
}

function BellSkeleton() {
  return (
    <div aria-busy aria-label="Loading notifications">
      {[0, 1, 2].map((i) => (
        <div key={i} className="flex gap-2.5 py-2 pr-2 pl-4">
          <Skeleton className="size-6 rounded-xs" />
          <div className="flex-1 space-y-1.5 pt-0.5">
            <Skeleton className="h-3.5 w-3/5" />
            <Skeleton className="h-3 w-4/5" />
          </div>
        </div>
      ))}
    </div>
  );
}

/** The empty inbox: a small celebration, once per open. */
export function CaughtUp({ body = "Nothing new. New notifications land here and on the bell." }: { body?: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="flex flex-col items-center justify-center gap-1.5 px-6 py-8 text-center">
      <motion.div
        initial={reduce ? { opacity: 0 } : { scale: 0.6, rotate: -18, opacity: 0 }}
        animate={{ scale: 1, rotate: 0, opacity: 1 }}
        transition={spring}
        className="mb-1 grid size-10 place-items-center rounded-md bg-live/12 text-live shadow-pop"
      >
        <PartyPopper size={18} strokeWidth={1.8} />
      </motion.div>
      <div className="font-display text-[15px] text-fg">You're all caught up</div>
      <div className="max-w-64 text-xs text-pretty text-fg-subtle">{body}</div>
    </div>
  );
}
