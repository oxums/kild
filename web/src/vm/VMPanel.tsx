// The machine's page: icon and name (both editable, staged), its state and
// address, the power buttons, and the tabs. It opens on the console, which
// works when nothing else does. Stop asks the system; Force off sits apart, in
// the ⋯ menu and behind an ignored stop, never beside Stop.
import { useQuery } from "@tanstack/react-query";
import { Camera, ChartSpline, CloudAlert, DatabaseBackup, GalleryVerticalEnd, MoreHorizontal, Play, Power, RotateCcw, Settings, SquareTerminal, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { lazy, Suspense, useEffect, useRef, useState, type KeyboardEvent } from "react";
import { actionItem, runAction } from "@/actions/registry";
import { envQuery, useStagedIds } from "@/api/queries";
import type { Icon, Resource } from "@/api/types";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { useNow } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { bootProgress, pullStatusLabel } from "@/lib/pull-format";
import { usePull } from "@/live/pull";
import { DeploymentsTab } from "@/panel/DeploymentsTab";
import { DeploymentSheet } from "@/panel/DeploymentSheet";
import { IconPicker } from "@/panel/IconPicker";
import { MetricsTab } from "@/panel/MetricsTab";
import { stage } from "@/panel/ops";
import { clearIconRequest, iconRequested, setPanel, useOnSignal } from "@/panel/panel-store";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { NameField } from "@/panel/ServicePanel";
import { SettingsTab } from "@/panel/SettingsTab";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Hold, Skeleton } from "@/ui/skeleton";
import { SwapLabel } from "@/ui/swap-label";
import { IconTabs } from "@/ui/tabs";
import { Tip } from "@/ui/tooltip";
import { BackupsTab } from "./BackupsTab";
import { cannot, systemName, troubleOf, upFor, vmIcon } from "./logic";
import { vmMenu } from "./menus";
import { newSnapshot, restart, start, stop } from "./ops";
import { AddressChip, Banner, MachineLine, Reveal } from "./parts";
import { useMachine } from "./queries";
import { SnapshotDialog, SnapshotsTab } from "./SnapshotsTab";
// The terminal (wterm and its WASM core) loads with the first console.
const Console = lazy(() => import("./Console").then((m) => ({ default: m.Console })));

type Tab = "console" | "deployments" | "metrics" | "snapshots" | "backups" | "settings";
const tabs = [
  { value: "console" as const, label: "Console", icon: SquareTerminal },
  { value: "deployments" as const, label: "Deployments", icon: GalleryVerticalEnd },
  { value: "metrics" as const, label: "Metrics", icon: ChartSpline },
  { value: "snapshots" as const, label: "Snapshots", icon: Camera },
  { value: "backups" as const, label: "Backups", icon: DatabaseBackup },
  { value: "settings" as const, label: "Settings", icon: Settings },
];
/** What a service's tab is called here (links, Alt+Shift+1…5 and the palette ask for a service's). */
const alias: Record<string, Tab> = { shell: "console", variables: "snapshots", files: "backups" };

export function VMPanel({ envId, vmId, tab, onTabChange, onClose }: { envId: string; vmId: string; tab: string; onTabChange(tab: string): void; onClose(): void }) {
  const { r, q, v, m } = useMachine(envId, vmId);
  const loading = useQuery(envQuery(envId)).isPending;
  const current: Tab = tabs.find((t) => t.value === (alias[tab] ?? tab))?.value ?? "console";
  const reduce = useReduce();
  const fade = useSpring("snappy");

  const handle = useRef({ setTab: onTabChange, close: onClose });
  useEffect(() => {
    handle.current = { setTab: onTabChange, close: onClose };
  });
  useEffect(() => {
    setPanel({ envId, resourceId: vmId, setTab: (t) => handle.current.setTab(alias[t] ?? t), close: () => handle.current.close() });
    return () => setPanel(null);
  }, [envId, vmId]);

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || e.defaultPrevented) return;
    if ((e.target as HTMLElement).closest("input, textarea, [contenteditable], [role=dialog]")) return;
    e.preventDefault();
    onClose();
  };

  if (!r)
    return (
      <div className="flex h-full flex-col pt-4">
        {loading ? (
          <div className="flex items-center gap-1.5">
            <Skeleton className="size-10 rounded-md" />
            <Skeleton className="h-8 w-40" />
          </div>
        ) : (
          <EmptyState
            icon={X}
            title="This machine is gone"
            body="It was deleted, or the draft that added it was discarded. A deleted machine can be brought back with History › Revert while its disk is kept."
            action={<IconButton label="Close panel" icon={X} variant="outline" onClick={onClose} />}
          />
        )}
      </div>
    );

  const ci = v?.cloudInit;
  const failed = m.state === "failed" || m.state === "crashed" || !!r.status?.lastDeployFailed;
  const trouble = troubleOf(v, r.status);
  const fills = current === "console";
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from anywhere inside it
    <section ref={inOrder} aria-label={`${r.name} machine panel`} className="flex h-full flex-col gap-3 pt-4" onKeyDown={onKeyDown}>
      <Header envId={envId} r={r} tab={current} onTabChange={onTabChange} />
      {/* What is wrong with the machine comes before the tab, so that it pushes nothing down. */}
      {q.isLoading ? (
        <Hold />
      ) : (
        <>
          <Reveal show={failed}>
            <Banner
              icon={TriangleAlert}
              tone="danger"
              title={m.state === "crashed" ? "It crashed." : "The last deployment failed."}
              body={r.status?.message || "The log of the deployment says why."}
              actions={
                <button type="button" className="k-ring rounded-[3px] text-accent underline-offset-2 hover:underline" onClick={() => runAction("service.deployments", { targets: [vmId], envId })}>
                  Open deployments
                </button>
              }
            />
          </Reveal>
          <Reveal show={!failed && !!trouble}>
            <Banner icon={TriangleAlert} tone="warning" title="Needs a look." body={trouble ?? ""} />
          </Reveal>
          <Reveal show={ci?.status === "error"}>
            <Banner
              icon={CloudAlert}
              tone="warning"
              title="Cloud-init failed."
              body="The machine runs, but a step of its first start did not work: a package or a command may be missing. Finish it on the console, or fix the text and add the machine again."
              errors={ci?.errors ?? []}
              log={ci?.log}
            />
          </Reveal>
        </>
      )}
      <div className="relative min-h-0 flex-1">
        <AnimatePresence initial={false}>
          <motion.div
            key={current}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: "blur(2px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, filter: "blur(2px)", transition: { duration: 0.1 } }}
            transition={fade}
            // 4px breathing room, offset back out, so focus rings are never clipped by the scroller.
            className={cn("absolute -inset-x-1 -top-1 bottom-0 px-1 pt-1", fills ? "overflow-hidden pb-2" : "overflow-x-hidden overflow-y-auto pb-6")}
            style={fills ? undefined : { scrollbarGutter: "stable" }}
          >
            {current === "console" && (
              <Suspense fallback={null}>
                <Console envId={envId} id={vmId} />
              </Suspense>
            )}
            {current === "deployments" && <DeploymentsTab envId={envId} resource={r} />}
            {current === "metrics" && <MetricsTab resourceId={vmId} requests={false} process />}
            {current === "snapshots" && <SnapshotsTab envId={envId} id={vmId} />}
            {current === "backups" && <BackupsTab envId={envId} id={vmId} deployed={!!r.status} />}
            {current === "settings" && <SettingsTab envId={envId} resource={r} />}
          </motion.div>
        </AnimatePresence>
      </div>
      <SnapshotDialog envId={envId} id={vmId} />
      <DeploymentSheet />
    </section>
  );
}

function Header({ envId, r, tab, onTabChange }: { envId: string; r: Resource; tab: Tab; onTabChange(t: string): void }) {
  const id = r.id;
  const { v, m, pending } = useMachine(envId, id);
  const staged = useStagedIds(envId).has(id);
  const now = useNow();
  const pull = usePull(r.status?.state === "deploying" ? r.status.deploymentId : undefined);
  const [renaming, setRenaming] = useState(false);
  const [picking, setPicking] = useState(false);
  useOnSignal("panel.rename", () => setRenaming(true));
  useOnSignal("panel.icon", () => setPicking(true));
  // A "Change icon" from the canvas that arrived before this machine was shown.
  const [served, setServed] = useState<string | null>(null);
  // store-read-ok: only asked when the machine changes; a later request arrives as the panel.icon signal
  if (served !== id && iconRequested(id)) {
    setServed(id);
    setPicking(true);
  }
  useEffect(() => {
    if (served) clearIconRequest(served);
  }, [served]);

  const entries = () => vmMenu(envId, id);
  const menu = useContextMenu(() => [actionItem("panel.rename"), actionItem("panel.icon"), mentionItem(resourceMention(envId, id)), { kind: "separator" }, ...entries(), { kind: "separator" }, actionItem("panel.close")]);
  const setIcon = (icon: Icon | null) => void stage(envId, id, { icon: icon ?? vmIcon(r.source?.image ?? "") }, "icon");
  const off = !m.on && m.state !== "unknown";
  const why = (a: Parameters<typeof cannot>[0]) => cannot(a, m, pending);
  const power = why(off ? "start" : "stop");
  const restartWhy = why("restart");
  const snapWhy = why("snapshot");
  const up = m.state === "running" && v?.startedAt ? upFor(v.startedAt, now) : undefined;

  return (
    <header className="flex flex-col gap-2.5" onContextMenu={menu}>
      <div className="flex items-center gap-1.5">
        <IconPicker value={r.icon} onChange={setIcon} open={picking} onOpenChange={setPicking}>
          <button
            type="button"
            aria-label="Change icon"
            className="grid size-11 shrink-0 place-items-center rounded-md transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] active:scale-[0.94] data-popup-open:bg-tint/[0.07]"
          >
            <ResourceIcon icon={r.icon} size={34} />
          </button>
        </IconPicker>
        <div className="relative flex min-w-0 flex-1 items-center gap-2">
          <NameField name={r.name} editing={renaming} onEditingChange={setRenaming} onSave={(name) => void stage(envId, id, { name }, "name")} />
          {staged && (
            <Tip content="Has staged changes">
              <span className="size-1.5 shrink-0 rounded-full bg-staged" />
            </Tip>
          )}
        </div>
        <div className="shrink-0 rounded-[14px] bg-surface p-1 shadow-[0_0_0_1px_var(--color-line)]">
          <IconTabs<Tab> aria-label="Machine sections" value={tab} onChange={(t) => onTabChange(t)} items={tabs} />
        </div>
      </div>
      <div className="flex items-center gap-1.5">
        <div className="flex min-w-0 flex-1 flex-col gap-0.5 pl-2.5">
          <MachineLine m={m} label={pullStatusLabel(pull)} progress={bootProgress(pull)} note={up} />
          <div className="flex h-[18px] min-w-0 items-center gap-1.5 text-2xs text-fg-subtle">
            <span className="shrink-0">{systemName(r.source?.image)}</span>
            {v?.address && (
              <>
                <span aria-hidden>·</span>
                <AddressChip address={v.address} className="mx-0 -ml-1" />
              </>
            )}
          </div>
        </div>
        <Button size="sm" variant={off ? "primary" : "secondary"} disabled={!!power} title={power || undefined} onClick={() => void (off ? start(envId, id) : stop(envId, id))}>
          <SwapLabel
            active={off ? "start" : "stop"}
            items={{
              start: (
                <>
                  <Play aria-hidden strokeWidth={1.9} /> Start
                </>
              ),
              stop: (
                <>
                  <Power aria-hidden strokeWidth={1.9} /> Stop
                </>
              ),
            }}
          />
        </Button>
        <IconButton label={restartWhy ? `Restart · ${restartWhy}` : "Restart"} icon={RotateCcw} size="icon-sm" variant="secondary" disabled={!!restartWhy} onClick={() => void restart(envId, id)} />
        <IconButton label={snapWhy ? `Snapshot · ${snapWhy}` : "Take a snapshot"} icon={Camera} size="icon-sm" variant="secondary" disabled={!!snapWhy} onClick={() => newSnapshot(id)} />
        <DropdownMenu entries={entries} align="end" trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" variant="ghost" />} />
      </div>
    </header>
  );
}
