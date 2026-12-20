// A queue card on the canvas, in the service card's visual language
// (docs/18-ui-design.md): icon and name in Cal Sans, then what it holds
// (ready · in flight) or its storage problem, a JetBrains Mono footer with the
// oldest waiting message's age and how many consumers it has, a red
// dead-letter badge by the name when any wait, and the depth graph on the
// right edge. The numbers proven to matter in queue consoles (SQS, Pub/Sub:
// backlog and oldest age; Cloudflare: consumers). Its size never depends on
// loaded data: every line has a fixed height, numbers sit in fixed-width
// tabular boxes and roll with a spring, and the graph's box is always there.
import { Clock, Users } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef } from "react";
import { useCanvasEnv, useCanvasResource, useIsStaged } from "@/canvas/ctx";
import { startRename, useIsRenaming } from "@/canvas/handle";
import { NodeIcon } from "@/canvas/NodeIcon";
import { rename } from "@/canvas/ops";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Skeleton } from "@/ui/skeleton";
import { ageShort, compact, consumerCount } from "./logic";
import { DepthSpark, Tick } from "./parts";
import { notDeployed, useQueue, useQueueLive, useQueueMetrics } from "./queries";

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
      aria-label="Queue name"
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

export function QueueNode({ id }: { id: string }) {
  const envId = useCanvasEnv();
  const r = useCanvasResource(envId, id);
  const q = useQueue(id);
  const v = q.data;
  const deployed = !!v;
  const metrics = useQueueMetrics(id, deployed).data;
  useQueueLive(envId, id);
  const staged = useIsStaged(envId, id);
  const renaming = useIsRenaming(id);
  const width = useSetting("ui.canvas.node.width");
  const height = useSetting("ui.canvas.node.height");
  const points = useSetting("ui.queues.spark_points");
  const warnAfter = useSetting("ui.queues.age_warn");
  const spring = useSpring("bouncy");
  if (!r) return <div style={{ width, height }} />;

  const s = v?.stats;
  const missing = q.isError && notDeployed(q.error);
  const old = !!s && s.ready > 0 && warnAfter > 0 && s.oldestAgeMs > warnAfter;
  const dead = s?.dead ?? 0;
  const consumers = consumerCount(v);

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
          <AnimatePresence initial={false}>
            {dead > 0 && (
              <motion.span
                key="dead"
                title={`${dead} dead ${dead === 1 ? "letter" : "letters"}: delivery failed too often. Retry them from the menu or the Dead tab.`}
                className="inline-flex h-5 shrink-0 items-center gap-1 rounded-full bg-danger/15 px-1.5 font-mono text-2xs text-danger"
                initial={{ scale: 0.6, opacity: 0 }}
                animate={{ scale: 1, opacity: 1 }}
                exit={{ scale: 0.6, opacity: 0, transition: { duration: 0.12 } }}
                transition={spring}
              >
                <Tick value={compact(dead)} className="min-w-[2ch] justify-items-end" />
                <span className="font-sans">dead</span>
              </motion.span>
            )}
          </AnimatePresence>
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
            <span className="inline-flex items-baseline gap-1 font-mono text-2xs">
              <Tick value={compact(s.ready)} className="min-w-[4ch] justify-items-end text-fg-muted" />
              <span className="font-sans text-fg-faint">ready ·</span>
              <Tick value={compact(s.inflight)} className="min-w-[4ch] justify-items-end text-fg-muted" />
              <span className="font-sans text-fg-faint">in flight</span>
            </span>
          )}
        </div>
        <div id={`k-status-${id}`} className="absolute right-20 bottom-3 left-3.5 flex h-4 items-center justify-between gap-2 font-mono text-2xs tabular">
          <span className="inline-flex items-center gap-1" title={s ? (s.ready ? "Age of the oldest message waiting for a consumer" : "Nothing waits") : undefined}>
            <Clock size={11} aria-hidden className={cn("shrink-0 transition-[color] duration-[calc(200ms*var(--k-dur,1))] ease-out", old ? "text-warning" : "text-fg-faint")} />
            <Tick value={s ? (s.ready ? ageShort(s.oldestAgeMs) : "none") : "–"} className={cn("min-w-[4ch] transition-[color] duration-[calc(200ms*var(--k-dur,1))] ease-out", old ? "text-warning" : "text-fg-muted")} />
          </span>
          <span className="inline-flex items-center gap-1" title={v ? `${v.consumers.length} pull clients · ${v.push.length} push targets · ${v.functions.length} functions` : undefined}>
            <Users size={11} aria-hidden className="shrink-0 text-fg-faint" />
            <Tick value={v ? String(consumers) : "–"} className="min-w-[2ch] justify-items-end text-fg-muted" />
          </span>
        </div>
        <div className="absolute top-3.5 right-3.5 bottom-3.5 flex w-14 items-center" title="Messages ready, recent samples">
          <DepthSpark values={metrics?.map((m) => m.ready) ?? []} points={points} className="h-10 w-full" />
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
