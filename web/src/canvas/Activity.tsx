// The project's activity feed (docs/12-ui-ux.md #17): who applied what, which deployments went
// live, failed or crashed. A button in the canvas bar with an unread dot opens it; entries
// arrive live ("activity" events on project.<id>) and link to their deployment (logs, diff).
import { Popover } from "@base-ui/react/popover";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { ArrowRightLeft, ArrowUpRight, CircleCheck, CircleSlash, CircleX, Clock, Copy, GitCommitHorizontal, Hammer, History, CirclePause, CirclePlay, Rocket, RotateCw, ScrollText, Trash2, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { api } from "@/api/api";
import { router } from "@/app/router";
import { envQuery, qk, useProjects } from "@/api/queries";
import type { ActivityItem, EnvironmentView } from "@/api/types";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useTopic } from "@/live/LiveProvider";
import { errorText } from "@/panel/ops";
import { openDeployment, type SheetTab } from "@/panel/panel-store";
import { useContextMenu } from "@/ui/context-menu";
import { copyText } from "./ops";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { SpinnerScan } from "@/ui/spinners";
import { SettingText } from "@/settings/SettingLink";
import { Truncated } from "@/ui/tooltip";

const KIND: Record<string, { icon: LucideIcon; tone: string }> = {
  "changes.applied": { icon: GitCommitHorizontal, tone: "text-accent" },
  "deploy.started": { icon: Rocket, tone: "text-fg-muted" },
  "deploy.succeeded": { icon: CircleCheck, tone: "text-live" },
  "deploy.failed": { icon: CircleX, tone: "text-crashed" },
  "deploy.crashed": { icon: CircleX, tone: "text-crashed" },
  "deploy.cancelled": { icon: CircleSlash, tone: "text-fg-subtle" },
  "deploy.restarted": { icon: RotateCw, tone: "text-fg-muted" },
  "deploy.paused": { icon: CirclePause, tone: "text-paused" },
  "deploy.resumed": { icon: CirclePlay, tone: "text-live" },
  "deploy.removed": { icon: Trash2, tone: "text-fg-subtle" },
  // A replica or a volume is on another node now (D356).
  "deploy.moved": { icon: ArrowRightLeft, tone: "text-accent" },
  "cron.ran": { icon: Clock, tone: "text-fg-muted" },
};

const seenKey = (pid: string) => `kild.activity.seen.${pid}`;
const readSeen = (pid: string) => Number(localStorage.getItem(seenKey(pid)) ?? 0);

export function ActivityButton({ envId }: { envId: string }) {
  const view = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => ({ pid: v.environment.projectId }) }).data;
  const pid = view?.pid ?? "";
  const pageSize = useSetting("ui.activity.page_size");
  useTopic(pid ? `project.${pid}` : null);
  const q = useInfiniteQuery({
    queryKey: qk.activity(pid),
    queryFn: ({ pageParam }) => api.activity(pid, pageParam, pageSize),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => (last.length < pageSize ? undefined : last.at(-1)?.seq),
    enabled: !!pid,
  });
  const items = q.data?.pages.flat() ?? [];
  const envNames = new Map(useProjects().data?.environments.map((e) => [e.id, e.name]));
  const [open, setOpen] = useState(false);
  const [seen, setSeen] = useState(() => (pid ? readSeen(pid) : 0));
  const newest = items[0]?.seq ?? 0;
  const unread = !open && newest > seen && seen > 0;
  const spring = useSpring("bouncy");
  const popupRef = useRef<HTMLDivElement>(null);

  const onOpenChange = (o: boolean) => {
    setOpen(o);
    // Opening and closing both count as reading: entries that arrived while open are seen.
    if (pid) {
      localStorage.setItem(seenKey(pid), String(newest));
      setSeen(newest);
    }
  };
  // First visit: everything so far counts as seen, so the dot means "new since you looked".
  if (pid && newest && seen === 0) {
    localStorage.setItem(seenKey(pid), String(newest));
    setSeen(newest);
  }

  return (
    <Popover.Root open={open} onOpenChange={onOpenChange}>
      <span className="relative">
        <Popover.Trigger render={<IconButton label={unread ? "Activity, new entries" : "Activity"} icon={History} size="icon-sm" className="rounded-full" />} />
        <AnimatePresence>
          {unread && (
            <motion.span
              aria-hidden
              className="pointer-events-none absolute top-1 right-1 size-1.5 rounded-full bg-accent"
              initial={{ scale: 0 }}
              animate={{ scale: 1 }}
              exit={{ scale: 0 }}
              transition={spring}
            />
          )}
        </AnimatePresence>
      </span>
      <Popover.Portal>
        <Popover.Positioner side="top" align="center" sideOffset={10} collisionPadding={12} className="z-50">
          <Popover.Popup
            aria-label="Activity"
            ref={popupRef}
            // Keyboard opens land on the first entry; pointer opens focus the panel so no ring flashes.
            initialFocus={(t) => (t === "keyboard" ? true : popupRef.current)}
            className={cn(
              "flex max-h-[min(460px,var(--available-height))] w-[380px] origin-(--transform-origin) flex-col overflow-hidden rounded-lg bg-overlay shadow-float outline-none backdrop-blur-xl",
              "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
              "data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(120ms*var(--k-dur,1))]",
            )}
          >
            <header className="flex h-10 shrink-0 items-center border-b border-line px-3 text-xs font-medium text-fg-muted">Activity</header>
            <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-1">
              {q.isPending ? (
                <p className="flex items-center gap-2 px-2 py-6 text-xs text-fg-subtle">
                  <SpinnerScan size={14} /> Loading activity…
                </p>
              ) : q.error ? (
                <p className="px-2 py-6 text-xs text-danger">
                  <SettingText text={errorText(q.error)} />
                </p>
              ) : items.length === 0 ? (
                <p className="px-2 py-6 text-center text-xs text-fg-subtle">Nothing yet. Deploys and applied changes show up here.</p>
              ) : (
                <ul>
                  <AnimatePresence initial={false}>
                    {items.map((a) => (
                      <Entry key={a.seq} a={a} envId={envId} envName={a.environmentId && envNames.get(a.environmentId)} onOpen={() => setOpen(false)} />
                    ))}
                  </AnimatePresence>
                </ul>
              )}
              {q.hasNextPage && (
                <Button size="xs" variant="ghost" className="my-1 w-full" disabled={q.isFetchingNextPage} onClick={() => void q.fetchNextPage()}>
                  {q.isFetchingNextPage ? "Loading…" : "Older"}
                </Button>
              )}
            </div>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

function Entry({ a, envId, envName, onOpen }: { a: ActivityItem; envId: string; envName?: string | false; onOpen(): void }) {
  const spring = useSpring("snappy");
  const { icon: I, tone } = KIND[a.kind] ?? { icon: History, tone: "text-fg-muted" };
  const otherEnv = a.environmentId && a.environmentId !== envId;
  // shortcut: entries from other environments aren't links; jumping there would need a route change.
  const link = a.deploymentId && a.resourceId && !otherEnv;
  // The deployment page lives in the service panel: select the service, then open it.
  const open = (tab?: SheetTab) => {
    onOpen();
    void router.navigate({ to: ".", search: (s) => ({ ...s, sel: a.resourceId }), replace: true });
    openDeployment(a.resourceId!, a.deploymentId!, tab);
  };
  const noLink = link ? false : otherEnv ? "It happened in another environment" : "Not about a deployment";
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open deployment", icon: ArrowUpRight, disabled: noLink, onSelect: () => open() },
    { kind: "item", label: "Build logs", icon: Hammer, disabled: noLink, onSelect: () => open("build") },
    { kind: "item", label: "Runtime logs", icon: ScrollText, disabled: noLink, onSelect: () => open("runtime") },
    { kind: "separator" },
    ...(a.resourceId ? [mentionItem(resourceMention(a.environmentId || envId, a.resourceId))] : []),
    { kind: "item", label: "Copy text", icon: Copy, onSelect: () => copyText([a.text, a.message].filter(Boolean).join("\n"), "the entry") },
  ]);
  const body = (
    <>
      <I size={14} className={cn("mt-0.5 shrink-0", tone)} aria-hidden />
      <span className="min-w-0 flex-1">
        <span className="block text-[13px] leading-5 text-fg">{a.text}</span>
        {a.message && <Truncated className="block text-2xs text-fg-subtle">{a.message}</Truncated>}
        <span className="block text-2xs text-fg-faint">
          {ago(a.time)}
          {a.actorId && a.actorId !== "system" ? ` · ${a.actorId}` : ""}
          {otherEnv ? ` · in ${envName || "another environment"}` : ""}
        </span>
      </span>
    </>
  );
  return (
    <motion.li layout="position" initial={{ opacity: 0, y: -6 }} animate={{ opacity: 1, y: 0 }} transition={spring}>
      {link ? (
        <button
          type="button"
          onClick={() => open()}
          onContextMenu={menu}
          className="flex w-full gap-2.5 rounded-sm px-2 py-1.5 text-left transition-colors duration-150 hover:bg-tint/[0.05] k-ring"
        >
          {body}
        </button>
      ) : (
        // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu only adds Copy; everything is reachable without it
        <div className="flex gap-2.5 px-2 py-1.5" onContextMenu={menu}>
          {body}
        </div>
      )}
    </motion.li>
  );
}
