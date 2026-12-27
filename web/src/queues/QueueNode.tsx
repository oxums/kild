// A queue card on the canvas, in the service card's visual language
// (docs/18-ui-design.md): icon and name in Cal Sans, then what it holds
// (ready · in flight) or its storage problem, a status line with how many
// consumers it has and the oldest waiting message's age, and the depth graph
// on the right edge. Dead letters, when there are any, take the place of what
// is in flight, in red. The numbers proven to matter in queue consoles (SQS, Pub/Sub:
// backlog and oldest age; Cloudflare: consumers). Its size never depends on
// loaded data: every line has a fixed height, numbers are left-aligned and
// roll with a spring, and the graph's box is always there.
import { Clock } from "lucide-react";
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
        <div className="mt-1 mr-14 h-4 truncate text-xs leading-4 text-fg-subtle">
          {v?.problem ? (
            <span className="text-danger" title={v.problem}>
              {v.problem}
            </span>
          ) : missing ? (
            "Deploy to create it"
          ) : !s ? (
            q.isError ? <span className="text-danger">Couldn't load</span> : <Skeleton className="mt-0.5 h-3 w-24" />
          ) : s.ready + s.inflight + dead === 0 ? (
            "Empty"
          ) : (
            <span className="inline-flex h-4 items-center gap-1" title={`${s.ready.toLocaleString()} waiting for a consumer, ${s.inflight.toLocaleString()} being worked on, ${dead.toLocaleString()} given up on after too many tries (the Dead tab retries them)`}>
              <Tick value={compact(s.ready)} className="text-fg-muted" /> ready
              {(dead > 0 || s.inflight > 0) && <span aria-hidden>·</span>}
              {/* One line has room for two: the dead ones need somebody, those in flight don't. */}
              {dead > 0 ? (
                <span className="inline-flex items-center gap-1 text-danger">
                  <Tick value={compact(dead)} /> dead
                </span>
              ) : (
                s.inflight > 0 && (
                  <>
                    <Tick value={compact(s.inflight)} className="text-fg-muted" /> in flight
                  </>
                )
              )}
            </span>
          )}
        </div>
        <div id={`k-status-${id}`} className="absolute right-16 bottom-3 left-3.5 flex h-4 items-center gap-1.5 text-xs leading-4 whitespace-nowrap">
          <span aria-hidden className={cn("size-1.5 shrink-0 rounded-full transition-colors duration-[calc(200ms*var(--k-dur,1))]", v?.problem ? "bg-crashed" : consumers > 0 ? "bg-live" : s?.ready ? "bg-warning" : "bg-old")} />
          <span className={cn("truncate", consumers > 0 ? "text-live" : s?.ready ? "text-warning" : "text-fg-subtle")} title={v ? `${v.consumers.length} pull clients · ${v.push.length} push targets · ${v.functions.length} functions` : undefined}>
            {missing ? "Not deployed" : !v ? "Queue" : consumers ? `${consumers} consumer${consumers === 1 ? "" : "s"}` : "No consumers"}
          </span>
          {s && s.ready > 0 && (
            <span className={cn("inline-flex shrink-0 items-center gap-1 tabular transition-colors duration-[calc(200ms*var(--k-dur,1))]", old ? "text-warning" : "text-fg-subtle")} title="Age of the oldest message waiting for a consumer">
              <Clock size={11} aria-hidden />
              <Tick value={ageShort(s.oldestAgeMs)} />
            </span>
          )}
        </div>
        <div className="absolute top-3.5 right-3.5 bottom-3.5 flex w-9 items-center" title="Messages ready, recent samples">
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
