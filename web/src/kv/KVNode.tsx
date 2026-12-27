// A key-value card on the canvas, in the service card's visual language
// (docs/18-ui-design.md): icon and name in Cal Sans with the store chip, then
// how many keys it holds and their size (or its store's problem), a status
// line with the namespace count, and its biggest
// namespaces as bars on the right edge. Its size never depends on loaded
// data: every line has a fixed height, numbers are left-aligned and roll
// with a spring, and the bars' box is always there.
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef } from "react";
import { useCanvasEnv, useCanvasResource, useIsStaged } from "@/canvas/ctx";
import { startRename, useIsRenaming } from "@/canvas/handle";
import { NodeIcon } from "@/canvas/NodeIcon";
import { rename } from "@/canvas/ops";
import { cn } from "@/lib/cn";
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
        <div className="flex h-6 items-center gap-2 pr-14">
          <NodeIcon icon={r.icon} name={r.name} size={20} />
          {renaming ? (
            <RenameInput envId={envId} id={id} name={r.name} />
          ) : (
            <span id={`k-title-${id}`} className="k-node-title truncate" onDoubleClick={(e) => (e.stopPropagation(), startRename(id))}>
              {r.name}
            </span>
          )}
          {v && v.store !== "builtin" && <StoreBadge store={v.store} />}
        </div>
        <div className="mt-1 mr-14 h-4 truncate text-xs leading-4 text-fg-subtle">
          {v?.problem ? (
            <span className="text-danger" title={v.problem}>
              {v.problem}
            </span>
          ) : missing ? (
            "Deploy to create it"
          ) : !s ? (
            q.isError ? <span className="text-danger">Couldn't load</span> : <Skeleton className="mt-0.5 h-3 w-24" />
          ) : s.keys === 0 ? (
            "Empty"
          ) : (
            <span className="inline-flex h-4 items-center gap-1" title="Counts include expired keys the sweeper has not removed yet">
              <Tick value={compact(s.keys)} className="text-fg-muted" /> {s.keys === 1 ? "key" : "keys"}
              <span aria-hidden>·</span>
              <Tick value={bytes(s.sizeBytes)} className="text-fg-muted" />
            </span>
          )}
        </div>
        <div id={`k-status-${id}`} className="absolute right-16 bottom-3 left-3.5 flex h-4 items-center gap-1.5 text-xs leading-4 whitespace-nowrap">
          <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full transition-colors duration-[calc(200ms*var(--k-dur,1))]", v?.problem ? "bg-crashed" : v ? "bg-live" : "bg-old")} />
          <span className={cn("truncate", v?.problem ? "text-danger" : v ? "text-live" : "text-fg-subtle")} title={s ? `Store version ${s.version}: every write moves it` : undefined}>
            {missing ? "Not deployed" : !v ? "Key-value store" : v.problem ? "Not ready" : spaces > 1 ? `${spaces} namespaces` : "Ready"}
          </span>
        </div>
        <div className="absolute top-3.5 right-3.5 bottom-3.5 flex w-9 items-center" title="Largest namespaces">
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
