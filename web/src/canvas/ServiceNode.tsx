// A service card on the canvas (docs/ui/canvas.png). The engine positions
// it (engine/NodeLayer.tsx) and draws selection, drag lift and drop target
// from the shell's data attributes; everything shown here comes from this
// resource's own slice of the query cache, so a status change re-renders one
// card, not the canvas. Attached volumes are footer tabs under the card, one
// row each in mount order (D46), each selectable on its own; their count, not
// their loaded usage, sets the card's height, so nothing shifts later.
import { AnimatePresence, motion } from "motion/react";
import { memo, useEffect, useRef, type KeyboardEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { envQuery } from "@/api/queries";
import type { EnvironmentView, FileView, Volume } from "@/api/types";
import { HaBadge, HaStatus } from "@/data/ha/HaBadge";
import { isGroup } from "@/data/ha/parts";
import { Skeleton } from "@/ui/skeleton";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { openContextMenu } from "@/ui/context-menu";
import { ServiceStatus, serviceStatus } from "@/ui/status";
import { attachRows, moreLabel, usageLine } from "./attach";
import { useCanvasEnv, useCanvasResource, useIsStaged } from "./ctx";
import { DomainLine } from "./DomainLine";
import { cardLinks } from "./domains";
import { useStoreValue, type CanvasStore } from "./engine/store";
import { canvasHandle, startRename, useIsRenaming } from "./handle";
import { volumeMenu } from "./menus";
import { NodeIcon } from "./NodeIcon";
import { rename } from "./ops";
import { cardSeries, useReportsStats } from "./functionSeries";
import { Sparklines } from "./Sparklines";
import { StateDots } from "./StateDots";
import { BucketNode } from "@/buckets/BucketNode";
import { QueueNode } from "@/queues/QueueNode";
import { KVNode } from "@/kv/KVNode";
import { VMNode } from "@/vm/VMNode";
import { FileTab, useFileDrop } from "@/panel/files/FileTab";
import { ScanShield } from "@/scan/ScanShield";
import { StaticBadge } from "@/static/StaticBadge";
import { SizingChip } from "@/insight/SizingChip";
import { gpuCount } from "@/gpu/logic";
import { cardDots, cardNote } from "@/nodes/placement-logic";
import { portsElsewhere } from "@/ports/logic";
import { usePlaces } from "@/nodes/placement-queries";
import { NodeDots } from "@/nodes/Replicas";

function RenameInput({ envId, id, name }: { envId: string; id: string; name: string }) {
  const ref = useRef<HTMLInputElement>(null);
  useEffect(() => {
    ref.current?.focus();
    ref.current?.select();
  }, []);
  const done = (commit: boolean) => {
    const v = ref.current?.value ?? name;
    startRename(null);
    if (commit) void rename(envId, id, v);
  };
  return (
    <input
      ref={ref}
      defaultValue={name}
      aria-label="Service name"
      spellCheck={false}
      // data-nodrag: typing and selecting text must not move the canvas.
      data-nodrag
      className="k-node-title min-w-0 flex-1 rounded-[5px] bg-tint/[0.06] px-1 -mx-1 outline-none ring-1 ring-accent/60"
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.key === "Enter") done(true);
        if (e.key === "Escape") done(false);
      }}
      onBlur={() => done(true)}
    />
  );
}

/** A size group's name (D48), from the env view. */
function useGroupName(group: string | undefined) {
  const envId = useCanvasEnv();
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.sizeGroups?.find((g) => g.id === group)?.name, enabled: !!group }).data;
}

/**
 * `228mb/3gb`, or `228mb · media` in a size group: used bright, the rest dimmed (JetBrains Mono, fixed digits
 * so updates never jiggle). `not deployed · 10gb` before the first deployment; a shimmer while it is measured.
 */
function Usage({ volume }: { volume: Pick<Volume, "usedBytes" | "sizeBytes" | "usage" | "sizeGroup"> }) {
  const name = useGroupName(volume.sizeGroup);
  const line = usageLine(volume, volume.sizeGroup ? (name ?? "group") : undefined);
  const snappy = useSpring("snappy");
  return (
    <span className="flex shrink-0 items-center tabular" title={line.label}>
      {/* The number fades in over the shimmer when the first measurement lands; later updates just change digits. */}
      <AnimatePresence initial={false} mode="popLayout">
        {line.used === null ? (
          <motion.span key="measuring" exit={{ opacity: 0, transition: { duration: 0.12 } }}>
            <Skeleton className="h-2.5 w-9" />
          </motion.span>
        ) : (
          <motion.span key={volume.usage ?? "measured"} className={volume.usage === "notDeployed" ? "text-fg-subtle" : "text-fg-muted"} initial={{ opacity: 0, y: 3 }} animate={{ opacity: 1, y: 0 }} transition={snappy}>
            {line.used}
          </motion.span>
        )}
      </AnimatePresence>
      <span className="whitespace-pre text-fg-subtle">{line.rest}</span>
    </span>
  );
}

/** One attached volume: its own selection ring, its own menu, its own panel (double-click or Enter). */
function VolumeTab({ store, volume, height, last }: { store: CanvasStore; volume: Volume; height: number; last: boolean }) {
  const selected = useStoreValue(store, `sel:${volume.id}`, () => store.selected.has(volume.id));
  const select = () => {
    if (!store.selected.has(volume.id) || store.selected.size > 1) canvasHandle.get()?.select([volume.id]);
  };
  return (
    // A tab inside the card's role=button: Enter and Space open it; the card keeps the arrow-key focus model.
    <div
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
      role="button"
      tabIndex={0}
      aria-pressed={selected}
      aria-label={`Volume ${volume.name}, ${usageLine(volume, volume.sizeGroup ? "its size group" : undefined).label}, mounted at ${volume.mountPath}`}
      data-select-id={volume.id}
      data-selected={selected || undefined}
      data-last={last || undefined}
      className="k-tab flex items-center justify-between gap-3 px-3.5 font-mono text-2xs"
      style={{ height }}
      title={`${volume.name} · mounted at ${volume.mountPath}`}
      onKeyDown={(e: KeyboardEvent) => {
        if (e.key !== "Enter" && e.key !== " ") return;
        e.preventDefault();
        e.stopPropagation();
        canvasHandle.get()?.openResource(volume.id);
      }}
      onContextMenu={(e) => {
        e.stopPropagation();
        select();
        openContextMenu(e, volumeMenu(volume.id));
      }}
    >
      <span className="truncate text-fg-subtle">{volume.name}</span>
      <Usage volume={volume} />
    </div>
  );
}

/** The tab stack: rows grow in and out with a spring when you attach or detach (your action, not a load). Volumes, then files (D46). */
function Tabs({ store, serviceId, volumes, files, height }: { store: CanvasStore; serviceId: string; volumes: Volume[]; files: FileView[]; height: number }) {
  const max = useSetting("ui.canvas.attach.max_tabs");
  const spring = useSpring("bouncy");
  const rows = attachRows(volumes, files, max);
  return (
    <AnimatePresence initial={false}>
      {rows.map((row, i) =>
        row.kind === "volume" ? (
          <motion.div
            key={row.volume.id}
            className="k-tab-row"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height, opacity: 1 }}
            exit={{ height: 0, opacity: 0, transition: { duration: 0.16 } }}
            transition={spring}
          >
            <VolumeTab store={store} volume={row.volume} height={height} last={i === rows.length - 1} />
          </motion.div>
        ) : row.kind === "file" ? (
          <motion.div
            key={row.file.id}
            className="k-tab-row"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height, opacity: 1 }}
            exit={{ height: 0, opacity: 0, transition: { duration: 0.16 } }}
            transition={spring}
          >
            <FileTab store={store} file={row.file} height={height} last={i === rows.length - 1} />
          </motion.div>
        ) : (
          // The rest, folded: opens the service's Config files tab.
          <motion.div key="more" className="k-tab-row" initial={{ height: 0, opacity: 0 }} animate={{ height, opacity: 1 }} exit={{ height: 0, opacity: 0, transition: { duration: 0.16 } }} transition={spring}>
            <button
              type="button"
              className="k-tab flex w-full items-center px-3.5 font-mono text-2xs text-fg-subtle"
              style={{ height }}
              data-last
              title="Show every mounted file"
              onClick={() => canvasHandle.get()?.openResource(serviceId, "files")}
            >
              {moreLabel(row)}
            </button>
          </motion.div>
        ),
      )}
    </AnimatePresence>
  );
}

export const ServiceNode = memo(function ServiceNode({ id, store }: { id: string; store: CanvasStore }) {
  const envId = useCanvasEnv();
  const r = useCanvasResource(envId, id);
  const staged = useIsStaged(envId, id);
  const renaming = useIsRenaming(id);
  const width = useSetting("ui.canvas.node.width");
  const height = useSetting("ui.canvas.node.height");
  const volumeH = useSetting("ui.canvas.node.volume_height");
  const spring = useSpring("bouncy");
  const drop = useFileDrop(envId, id, !!r && r.kind !== "volume" && r.kind !== "bucket" && r.kind !== "static" && r.kind !== "queue" && r.kind !== "kv" && r.kind !== "vm");
  const stats = useReportsStats(id);
  // Where its replicas and its data are (D356). Empty with one machine.
  const places = usePlaces(envId, id, r ? [id, ...r.volumes.map((v) => v.id)] : undefined, r?.status?.deploymentId);

  if (!r) return <div style={{ width, height }} />;
  if (r.kind === "bucket") return <BucketNode id={id} />;
  if (r.kind === "queue") return <QueueNode id={id} />;
  if (r.kind === "kv") return <KVNode id={id} />;
  if (r.kind === "vm") return <VMNode id={id} store={store} />;
  const isVolume = r.kind === "volume";
  const note = cardNote(places.volumes, places.replicas);
  const known = r.status ? serviceStatus(r.status).tone : "old";
  const waits = note?.kind === "waits";
  const tone = (waits ? ["live", "sleeping", "crashed", ...(note.held ? ["building"] : [])] : note?.status ? ["live", "sleeping"] : []).includes(known) && !isGroup(r) ? "old" : known;
  const replicas = waits ? [] : places.replicas; // "Waiting" says it all
  const own = <ServiceStatus status={r.status} notDeployedLabel="Not deployed" className="font-sans text-xs" problem={r.routeErrors?.[0]?.message} waits={note} />;

  return (
    <div className="k-node group/node" data-staged={staged || undefined} data-tone={tone} style={{ width }} {...drop.props}>
      {!isVolume && <StateDots store={store} id={id} tone={waits && tone !== known ? "waiting" : tone} />}
      <div className="k-card relative" style={{ height }}>
        <AnimatePresence>
          {drop.over && (
            // A file dragged from the desktop: drop to mount it (the overlay floats, nothing moves).
            <motion.div
              key="drop"
              className="pointer-events-none absolute inset-0 z-10 grid place-items-center rounded-[inherit] bg-overlay/80 text-xs text-fg shadow-[inset_0_0_0_2px_var(--color-accent)] backdrop-blur-sm"
              initial={{ opacity: 0, scale: 0.98 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
              transition={spring}
            >
              Drop to mount as a file
            </motion.div>
          )}
        </AnimatePresence>
        <div className="flex h-6 items-center gap-2 pr-10">
          <NodeIcon icon={r.icon} name={r.name} size={20} />
          {renaming ? (
            <RenameInput envId={envId} id={id} name={r.name} />
          ) : (
            <span id={`k-title-${id}`} className="k-node-title truncate" onDoubleClick={(e) => (e.stopPropagation(), startRename(id))}>
              {r.name}
            </span>
          )}
          {r.kind === "static" && <StaticBadge />}
          {isGroup(r) && <HaBadge envId={envId} id={id} />}
          {/* Close to the name and to each other, so the name keeps the room. */}
          <span className="-ml-1.5 flex shrink-0 -space-x-1 empty:hidden">
            {!isVolume && <ScanShield envId={envId} resourceId={id} />}
            {(r.kind === "service" || r.kind === "database" || r.kind === "cron") && <SizingChip envId={envId} resourceId={id} />}
          </span>
        </div>
        <DomainLine links={cardLinks(r)} name={r.name} />
        {isVolume ? (
          // A volume on its own: its usage, and how to attach it.
          <div id={`k-status-${id}`} className="absolute right-3.5 bottom-3 left-3.5 flex items-center justify-between gap-2 text-xs">
            <span className={note ? `truncate ${waits ? "text-waiting" : "text-warning"}` : "truncate text-fg-subtle"} title={note?.tip}>
              {note?.label ?? "Drop onto a service"}
            </span>
            <span className="font-mono text-2xs">
              <Usage volume={{ usedBytes: r.usedBytes ?? 0, sizeBytes: r.sizeBytes ?? 0, usage: r.usage, sizeGroup: r.sizeGroup }} />
            </span>
          </div>
        ) : (
          <>
            <div id={`k-status-${id}`} title={portsElsewhere(r.routePorts)} className="absolute bottom-3 left-3.5 right-16" style={{ paddingRight: cardDots(replicas).length * 9 || undefined }}>
              {isGroup(r) ? <HaStatus envId={envId} id={id}>{own}</HaStatus> : own}
              <NodeDots replicas={replicas} className="absolute inset-y-0 right-0 items-center" />
            </div>
            <div className="absolute top-3.5 right-3.5 bottom-3.5 w-9">
              <Sparklines id={id} series={cardSeries(r.kind, stats, gpuCount(r.config) > 0)} className="block size-full" />
            </div>
          </>
        )}
        <AnimatePresence>
          {staged && (
            <motion.span
              key="staged"
              aria-label="Staged changes"
              title="Staged changes, not deployed yet"
              className="k-staged-dot absolute -top-1 -right-1 size-3 rounded-full"
              initial={{ scale: 0.5, opacity: 0 }}
              animate={{ scale: 1, opacity: 1 }}
              exit={{ scale: 0.5, opacity: 0, transition: { duration: 0.12 } }}
              transition={spring}
            />
          )}
        </AnimatePresence>
      </div>
      <Tabs store={store} serviceId={id} volumes={r.volumes} files={r.files ?? []} height={volumeH} />
    </div>
  );
});
