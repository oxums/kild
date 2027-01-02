// The queue panel: opens when a queue is selected, like the bucket panel.
// Header (icon and name, both editable, staged), icon tabs (Messages,
// Metrics, Consumers, Settings; the tab is in the URL), a banner when its
// storage has a problem, and the queue's dialogs (send, purge, rotate), which
// menus open through store.ts even before this panel has mounted.
import { useQuery } from "@tanstack/react-query";
import { Activity, AlertTriangle, Inbox, Rocket, Settings, Users, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { actionItem, runAction } from "@/actions/registry";
import { envQuery, useResource, useStagedIds } from "@/api/queries";
import type { EnvironmentView, Icon } from "@/api/types";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { SettingText } from "@/settings/SettingLink";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { IconPicker } from "@/panel/IconPicker";
import { stage } from "@/panel/ops";
import { setPanel, useOnSignal } from "@/panel/panel-store";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { NameField } from "@/panel/ServicePanel";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Skeleton } from "@/ui/skeleton";
import { IconTabs } from "@/ui/tabs";
import { Tip } from "@/ui/tooltip";
import { ConsumersTab } from "./ConsumersTab";
import { PurgeDialog, RotateDialog, SendDialog } from "./dialogs";
import { queueMenu } from "./menus";
import { MessagesTab } from "./MessagesTab";
import { QueueMetricsTab } from "./MetricsTab";
import { QUEUE_ICON } from "./ops";
import { notDeployed, useQueue, useQueueLive } from "./queries";
import { QueueSettingsTab } from "./SettingsTab";
import { ManagedNote } from "@/iac/ManagedNote";
import { openQueueDialog, useQueueDialog } from "./store";

export type QueueTab = "messages" | "metrics" | "consumers" | "settings";

const tabs = [
  { value: "messages" as const, label: "Messages", icon: Inbox },
  { value: "metrics" as const, label: "Metrics", icon: Activity },
  { value: "consumers" as const, label: "Consumers", icon: Users },
  { value: "settings" as const, label: "Settings", icon: Settings },
];
/** Alt+Shift+1…5 run the service panel's tab actions; they map onto these by position. */
const SERVICE_TABS = ["deployments", "variables", "metrics", "shell", "settings"];

/** Whether the selected resource is a queue (CanvasPage picks the panel with it). */
export function useIsQueue(envId: string, id: string | undefined): boolean {
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => !!id && v.resources.some((r) => r.id === id && r.kind === "queue") }).data ?? false;
}

export function QueuePanel({ envId, queueId, tab, onTabChange, onClose }: { envId: string; queueId: string; tab: string; onTabChange(tab: string): void; onClose(): void }) {
  const r = useResource(envId, queueId);
  const q = useQueue(queueId, true);
  useQueueLive(envId, queueId);
  const v = q.data;
  const current: QueueTab = tabs.some((t) => t.value === tab) ? (tab as QueueTab) : "messages";
  const reduce = useReduce();
  const fade = useSpring("snappy");
  const dialog = useQueueDialog(queueId);
  const closeDialog = () => openQueueDialog(null);

  const handle = useRef({ setTab: onTabChange, close: onClose });
  useEffect(() => {
    handle.current = { setTab: onTabChange, close: onClose };
  });
  useEffect(() => {
    setPanel({
      envId,
      resourceId: queueId,
      setTab: (t) => {
        const i = SERVICE_TABS.indexOf(t);
        handle.current.setTab(i >= 0 ? (tabs[i]?.value ?? t) : t);
      },
      close: () => handle.current.close(),
    });
    return () => setPanel(null);
  }, [envId, queueId]);

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || e.defaultPrevented) return;
    if ((e.target as HTMLElement).closest("input, textarea, [contenteditable], [role=dialog], [role=listbox], [role=grid]")) return;
    e.preventDefault();
    onClose();
  };

  if (!r)
    return (
      <div className="flex h-full flex-col pt-4">
        <EmptyState icon={X} title="This queue is gone" body="It was deleted, or the draft that added it was discarded. Undo the delete from its toast, or discard the change in Review, to bring it back." action={<IconButton label="Close panel" icon={X} variant="outline" onClick={onClose} />} />
      </div>
    );

  // Staged, not created yet: only Settings works (it is staged with the queue).
  const missing = q.isError && notDeployed(q.error);
  const needsQueue = current !== "settings";

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from anywhere inside it
    <section ref={inOrder} aria-label={`${r.name} queue panel`} className="flex h-full flex-col gap-4 pt-4" onKeyDown={onKeyDown}>
      <Header envId={envId} id={queueId} tab={current} onTabChange={onTabChange} onClose={onClose} />
      <AnimatePresence initial={false}>
        {v?.problem && (
          <motion.div key="problem" initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} transition={fade} className="-mt-1 overflow-hidden">
            <div role="alert" className="flex items-start gap-2.5 rounded-lg bg-danger/10 px-3 py-2.5 text-xs text-pretty text-fg-muted shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]">
              <AlertTriangle size={14} className="mt-px shrink-0 text-danger" aria-hidden />
              <span className="min-w-0 flex-1">
                <span className="font-medium text-danger">Storage not ready. </span>
                <SettingText text={v.problem} />
              </span>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      <div className="relative min-h-0 flex-1">
        <AnimatePresence initial={false}>
          <motion.div
            key={current}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: "blur(2px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, filter: "blur(2px)", transition: { duration: 0.1 } }}
            transition={fade}
            className={cn("absolute -inset-x-1 -top-1 bottom-0 px-1 pt-1", current === "messages" && v ? "flex flex-col overflow-hidden" : "overflow-x-hidden overflow-y-auto pb-6 [scrollbar-width:thin]")}
            style={current === "messages" && v ? undefined : { scrollbarGutter: "stable" }}
          >
            {needsQueue && q.isPending ? (
              <TabSkeleton />
            ) : needsQueue && missing ? (
              <NotDeployed name={r.name} />
            ) : needsQueue && q.isError ? (
              <EmptyState icon={AlertTriangle} title="Couldn't load the queue" body={q.error instanceof Error ? q.error.message : String(q.error)} action={<Button onClick={() => q.refetch()}>Try again</Button>} />
            ) : (
              <>
                {current === "messages" && <MessagesTab envId={envId} queueId={queueId} />}
                {current === "metrics" && <QueueMetricsTab envId={envId} queueId={queueId} />}
                {current === "consumers" && <ConsumersTab envId={envId} queueId={queueId} />}
                {current === "settings" && (
                  <div>
                    <ManagedNote envId={envId} id={queueId} className="pb-4" />
                    <QueueSettingsTab envId={envId} queueId={queueId} />
                  </div>
                )}
              </>
            )}
          </motion.div>
        </AnimatePresence>
      </div>
      <SendDialog envId={envId} queueId={queueId} open={dialog?.kind === "send"} onClose={closeDialog} />
      <PurgeDialog envId={envId} queueId={queueId} open={dialog?.kind === "purge"} onClose={closeDialog} />
      <RotateDialog envId={envId} queueId={queueId} open={dialog?.kind === "rotate"} onClose={closeDialog} />
    </section>
  );
}

function TabSkeleton() {
  return (
    <div className="flex flex-col gap-2" aria-busy aria-label="Loading">
      {[0, 1, 2, 3].map((i) => (
        <Skeleton key={i} className="h-9 w-full" />
      ))}
    </div>
  );
}

function NotDeployed({ name }: { name: string }) {
  return (
    <EmptyState
      icon={Rocket}
      title="Not created yet"
      body={`${name} is staged in your draft. Deploy to create it with its address and tokens (QUEUE_URL, QUEUE_TOKEN). Its delivery settings can be set now in Settings.`}
      action={
        <Button variant="primary" icon={Rocket} onClick={() => runAction("canvas.review")}>
          Review and deploy
        </Button>
      }
    />
  );
}

function Header({ envId, id, tab, onTabChange, onClose }: { envId: string; id: string; tab: QueueTab; onTabChange(t: string): void; onClose(): void }) {
  const r = useResource(envId, id)!;
  const v = useQueue(id).data;
  const staged = useStagedIds(envId).has(id);
  const [renaming, setRenaming] = useState(false);
  const [picking, setPicking] = useState(false);
  useOnSignal("panel.rename", () => setRenaming(true));
  useOnSignal("panel.icon", () => setPicking(true));
  const menu = useContextMenu(() => [actionItem("panel.rename"), actionItem("panel.icon"), mentionItem(resourceMention(envId, id)), { kind: "separator" }, ...queueMenu(envId, id)]);
  const setIcon = (icon: Icon | null) => void stage(envId, id, { icon: icon ?? { ...QUEUE_ICON } }, "icon");

  return (
    <header className="flex items-center gap-3" onContextMenu={menu}>
      <IconPicker value={r.icon} onChange={setIcon} open={picking} onOpenChange={setPicking}>
        <button
          type="button"
          aria-label="Change icon"
          className="grid size-11 shrink-0 place-items-center rounded-md transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] active:scale-[0.94] data-popup-open:bg-tint/[0.07]"
        >
          <ResourceIcon icon={r.icon} size={34} />
        </button>
      </IconPicker>
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2">
          <NameField name={r.name} editing={renaming} onEditingChange={setRenaming} onSave={(name) => void stage(envId, id, { name }, "name")} />
          {staged && (
            <Tip content="Has staged changes">
              <span className="size-1.5 shrink-0 rounded-full bg-staged" />
            </Tip>
          )}
        </div>
        <div className="h-4 truncate font-mono text-2xs leading-4 text-fg-subtle">{v ? `Queue · ${v.store}${v.ordering ? " · ordered groups" : ""}` : "Queue · not deployed yet"}</div>
      </div>
      <div className="shrink-0 rounded-[14px] bg-surface p-1 shadow-[0_0_0_1px_var(--color-line)]">
        <IconTabs<QueueTab> aria-label="Queue sections" value={tab} onChange={(t) => onTabChange(t)} items={tabs} />
      </div>
      <IconButton label="Close panel" shortcut={["escape"]} icon={X} variant="ghost" size="icon-sm" onClick={onClose} />
    </header>
  );
}
