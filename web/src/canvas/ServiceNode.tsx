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
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { openContextMenu } from "@/ui/context-menu";
import { ServiceStatus, serviceStatus } from "@/ui/status";
import { attachRows, moreLabel } from "./attach";
import { useCanvasEnv, useCanvasResource, useIsStaged } from "./ctx";
import { useStoreValue, type CanvasStore } from "./engine/store";
import { canvasHandle, startRename, useIsRenaming } from "./handle";
import { volumeMenu } from "./menus";
import { NodeIcon } from "./NodeIcon";
import { rename } from "./ops";
import { Sparklines } from "./Sparklines";
import { BucketNode } from "@/buckets/BucketNode";
import { FileTab, useFileDrop } from "@/panel/files/FileTab";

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
      className="k-node-title min-w-0 flex-1 rounded-[5px] bg-white/[0.06] px-1 -mx-1 outline-none ring-1 ring-accent/60"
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

/** `228mb/3gb`, or `228mb · media` in a size group: used bright, the rest dimmed (JetBrains Mono, fixed digits so updates never jiggle). */
function Usage({ used, size, group }: { used: number; size: number; group?: string }) {
  const name = useGroupName(group);
  return (
    <span className="shrink-0 tabular">
      <span className="text-fg-muted">{bytes(used)}</span>
      <span className="text-fg-subtle">{group ? ` · ${name ?? "group"}` : `/${bytes(size)}`}</span>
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
      aria-label={`Volume ${volume.name}, ${bytes(volume.usedBytes)}${volume.sizeGroup ? " used, in a size group" : ` of ${bytes(volume.sizeBytes)} used`}, mounted at ${volume.mountPath}`}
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
      <Usage used={volume.usedBytes} size={volume.sizeBytes} group={volume.sizeGroup} />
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
  const drop = useFileDrop(envId, id, !!r && r.kind !== "volume" && r.kind !== "bucket");

  if (!r) return <div style={{ width, height }} />;
  if (r.kind === "bucket") return <BucketNode id={id} />;
  const tone = r.status ? serviceStatus(r.status).tone : "old";
  const isVolume = r.kind === "volume";

  return (
    <div className="k-node group/node" data-staged={staged || undefined} data-tone={tone} style={{ width }} {...drop.props}>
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
        <div className="flex h-6 items-center gap-2 pr-14">
          <NodeIcon icon={r.icon} name={r.name} size={20} />
          {renaming ? (
            <RenameInput envId={envId} id={id} name={r.name} />
          ) : (
            <span id={`k-title-${id}`} className="k-node-title truncate" onDoubleClick={(e) => (e.stopPropagation(), startRename(id))}>
              {r.name}
            </span>
          )}
        </div>
        <div className="mt-1 h-4 truncate pr-14 text-xs leading-4 text-fg-subtle">{r.url ? r.url.replace(/\/$/, "") : ""}</div>
        {isVolume ? (
          // A volume on its own: its usage, and how to attach it.
          <div id={`k-status-${id}`} className="absolute right-3.5 bottom-3 left-3.5 flex items-center justify-between gap-2 text-xs">
            <span className="truncate text-fg-subtle">Drop onto a service</span>
            <span className="font-mono text-2xs">
              <Usage used={r.usedBytes ?? 0} size={r.sizeBytes ?? 0} group={r.sizeGroup} />
            </span>
          </div>
        ) : (
          <>
            <div id={`k-status-${id}`} className="absolute bottom-3 left-3.5 right-16">
              <ServiceStatus status={r.status} notDeployedLabel="Not deployed" className="font-sans text-xs" />
            </div>
            <div className="absolute top-3.5 right-3.5 bottom-3.5 w-9">
              <Sparklines id={id} className="block size-full" />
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
