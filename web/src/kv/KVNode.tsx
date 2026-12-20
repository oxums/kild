// A key-value card on the canvas, in the service card's visual language
// (docs/18-ui-design.md): icon and name in Cal Sans with the store chip, then
// how many keys it holds and their size (or its store's problem), a JetBrains
// Mono footer with the namespace count and the store version, and its biggest
// namespaces as bars on the right edge. Its size never depends on loaded
// data: every line has a fixed height, numbers sit in fixed-width tabular
// boxes and roll with a spring, and the bars' box is always there.
import { GitCommitVertical, Layers } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef } from "react";
import { useCanvasEnv, useCanvasResource, useIsStaged } from "@/canvas/ctx";
import { startRename, useIsRenaming } from "@/canvas/handle";
import { NodeIcon } from "@/canvas/NodeIcon";
import { rename } from "@/canvas/ops";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Skeleton } from "@/ui/skeleton";
import { compact } from "./logic";
import { NamespaceBars, StoreBadge, Tick } from "./parts";
import { notFound, useKV, useKVLive } from "./queries";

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
      aria-label="Key-value store name"
      spellCheck={false}
      data-nodrag
      className="k-node-title -mx-1 min-w-0 flex-1 rounded-[5px] bg-tint/[0.06] px-1 ring-1 ring-accent/60 outline-none"
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.key === "Enter") done(true);
        if (e.key === "Escape") done(false);
      }}
      onBlur={() => done(true)}
    />
  );
}

export function KVNode({ id }: { id: string }) {
  const envId = useCanvasEnv();
  const r = useCanvasResource(envId, id);
  const q = useKV(id);
  const v = q.data;
  useKVLive(envId, id);
  const staged = useIsStaged(envId, id);
  const renaming = useIsRenaming(id);
  const width = useSetting("ui.canvas.node.width");
  const height = useSetting("ui.canvas.node.height");
  const spring = useSpring("bouncy");
  if (!r) return <div style={{ width, height }} />;

  const s = v?.stats;
  const missing = q.isError && notFound(q.error);
  const spaces = v?.namespaces.filter((n) => n.keys > 0).length ?? 0;

  return (
    <div className="k-node group/node" data-staged={staged || undefined} data-tone={v && !v.problem ? "live" : v?.problem ? "crashed" : "old"} style={{ width }}>
      <div className="k-card relative" style={{ height }}>
        <div className="flex h-6 items-center gap-2 pr-20">
          <NodeIcon icon={r.icon} name={r.name} size={20} />
          {renaming ? (
            <RenameInput envId={envId} id={id} name={r.name} />
          ) : (
            <span id={`k-title-${id}`} className="k-node-title truncate" onDoubleClick={(e) => (e.stopPropagation(), startRename(id))}>
              {r.name}
            </span>
          )}
          {v && <StoreBadge store={v.store} />}
        </div>
        <div className="mt-1 h-4 truncate pr-20 text-xs leading-4 text-fg-subtle">
          {v?.problem ? (
            <span className="text-danger" title={v.problem}>
              {v.problem}
            </span>
          ) : missing ? (
            "Not deployed · deploy to create"
          ) : !s ? (
            q.isError ? <span className="text-danger">Couldn't load: open it to see why</span> : <Skeleton className="mt-0.5 h-3 w-32" />
          ) : (
            <span className="inline-flex items-baseline gap-1 font-mono text-2xs" title="Counts include expired keys the sweeper has not removed yet">
              <Tick value={compact(s.keys)} className="min-w-[4ch] justify-items-end text-fg-muted" />
              <span className="font-sans text-fg-faint">{s.keys === 1 ? "key" : "keys"} ·</span>
              <Tick value={bytes(s.sizeBytes)} className="min-w-[6ch] justify-items-end text-fg-muted" />
            </span>
          )}
        </div>
        <div id={`k-status-${id}`} className="absolute right-20 bottom-3 left-3.5 flex h-4 items-center justify-between gap-2 font-mono text-2xs tabular">
          <span className="inline-flex items-center gap-1" title={v ? `${spaces} namespaces with keys` : undefined}>
            <Layers size={11} aria-hidden className="shrink-0 text-fg-faint" />
            <Tick value={v ? String(spaces) : "–"} className="min-w-[2ch] text-fg-muted" />
          </span>
          <span className="inline-flex items-center gap-1" title={s ? `Store version ${s.version}: every write moves it` : undefined}>
            <GitCommitVertical size={11} aria-hidden className="shrink-0 text-fg-faint" />
            <Tick value={s ? compact(s.version) : "–"} className="min-w-[4ch] justify-items-end text-fg-muted" />
          </span>
        </div>
        <div className="absolute top-3.5 right-3.5 bottom-3.5 flex w-14 items-center" title="Largest namespaces">
          <NamespaceBars namespaces={v?.namespaces ?? []} className="w-full" />
        </div>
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
    </div>
  );
}
