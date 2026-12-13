// A bucket card on the canvas, in the service card's visual language
// (docs/18-ui-design.md): icon and name in Cal Sans, the S3 name on the second
// line with the usage bar right under it, a JetBrains Mono footer `1.2gb/10gb`
// with the max dimmed, and on the right edge the service card's stacked
// sparklines for data in, data out and bytes stored (stored.ts). Its size never
// depends on loaded data: every line has a fixed height, the graphs' box is
// always there (a quiet baseline until samples arrive) and numbers use tabular
// figures, so nothing shifts when the bucket list or metrics arrive. Deleted
// buckets in their grace period are greyed with the date they can be restored until.
import { Globe } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef } from "react";
import { useCanvasEnv, useCanvasResource, useIsStaged } from "@/canvas/ctx";
import { startRename, useIsRenaming } from "@/canvas/handle";
import { NodeIcon } from "@/canvas/NodeIcon";
import { rename } from "@/canvas/ops";
import { Sparklines } from "@/canvas/Sparklines";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Skeleton } from "@/ui/skeleton";
import { useBucketSetting } from "./config";
import { footer } from "./logic";
import { useBucket } from "./queries";
import { bucketSeries } from "./stored";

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
      aria-label="Bucket name"
      spellCheck={false}
      data-nodrag
      className="k-node-title -mx-1 min-w-0 flex-1 rounded-[5px] bg-white/[0.06] px-1 ring-1 ring-accent/60 outline-none"
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.key === "Enter") done(true);
        if (e.key === "Escape") done(false);
      }}
      onBlur={() => done(true)}
    />
  );
}

export function BucketNode({ id }: { id: string }) {
  const envId = useCanvasEnv();
  const r = useCanvasResource(envId, id);
  const q = useBucket(envId, id);
  const b = q.data;
  const staged = useIsStaged(envId, id);
  const renaming = useIsRenaming(id);
  const width = useSetting("ui.canvas.node.width");
  const height = useSetting("ui.canvas.node.height");
  const warn = useBucketSetting("ui.buckets.usage_warn");
  const spring = useSpring("bouncy");
  if (!r) return <div style={{ width, height }} />;

  const deleted = !!b?.deletedAt;
  const f = footer(b?.usage, b?.maxBytes ?? 0);
  const share = b?.maxBytes && b.usage ? Math.min(1, b.usage.bytes / b.maxBytes) : 0;
  const loading = q.isPending;
  const until = b?.restoreUntil ? new Date(b.restoreUntil).toLocaleDateString(undefined, { month: "short", day: "numeric" }) : "";

  return (
    <div className="k-node group/node" data-staged={staged || undefined} data-tone={b && !deleted ? "live" : "old"} style={{ width }}>
      <div className={cn("k-card relative transition-[opacity,filter] duration-300", deleted && "opacity-55 grayscale")} style={{ height }}>
        <div className="flex h-6 items-center gap-2 pr-14">
          <NodeIcon icon={r.icon} name={r.name} size={20} />
          {renaming ? (
            <RenameInput envId={envId} id={id} name={r.name} />
          ) : (
            <span id={`k-title-${id}`} className="k-node-title truncate" onDoubleClick={(e) => (e.stopPropagation(), startRename(id))}>
              {r.name}
            </span>
          )}
          {b?.public && !deleted && (
            <span title="Public read: anyone with an object's URL can download it" className="grid size-5 shrink-0 place-items-center rounded-full bg-warning/15 text-warning">
              <Globe size={11} strokeWidth={2.2} aria-label="Public" />
            </span>
          )}
        </div>
        <div className="mt-1 h-4 truncate pr-14 text-xs leading-4 text-fg-subtle">
          {loading ? <Skeleton className="mt-0.5 h-3 w-36" /> : deleted ? `Deleted · restores until ${until}` : b ? <span className="font-mono text-2xs">{b.s3Name}</span> : "Not deployed · deploy to create"}
        </div>
        {/* Usage against the max, right under the S3 name: scaled (composite-only), only when a max is set; nothing below it is in flow, so it never shifts anything. */}
        {b && b.maxBytes > 0 && !deleted && (
          <div aria-hidden className="mt-1.5 mr-14 h-[3px] overflow-hidden rounded-full bg-white/[0.06]">
            <motion.div className={cn("h-full w-full origin-left", share > warn ? "bg-danger" : "bg-accent/70")} initial={false} animate={{ scaleX: share }} transition={spring} />
          </div>
        )}
        <div id={`k-status-${id}`} className="absolute right-16 bottom-3 left-3.5 flex h-4 items-center justify-between gap-2 font-mono text-2xs tabular">
          <span className="truncate">
            <span className="text-fg-muted">{f.used}</span>
            <span className="text-fg-subtle">{f.max}</span>
          </span>
          <span className="shrink-0 font-sans text-fg-faint">S3</span>
        </div>
        <div className="absolute top-3.5 right-3.5 bottom-3.5 w-9" title="Data in · data out · stored">
          <Sparklines id={id} series={bucketSeries} className="block size-full" />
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
