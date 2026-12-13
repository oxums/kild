// Usage: bytes against the max (the volume panel's bar), objects, unfinished
// multipart uploads, and when it was measured (the gateway caches usage for
// s3.buckets.usage_refresh, so the number can lag a little behind uploads).
import { RefreshCw } from "lucide-react";
import { motion } from "motion/react";
import type { ReactNode } from "react";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { useBucketSetting } from "./config";
import { count } from "./logic";
import { refreshBuckets, useBucket } from "./queries";

function Stat({ label, value, hint }: { label: string; value: ReactNode; hint?: string }) {
  return (
    <div className="rounded-lg bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="text-2xs text-fg-subtle">{label}</div>
      <div className="mt-1 font-mono text-[15px] text-fg tabular">{value}</div>
      {hint && <div className="mt-0.5 h-4 truncate text-2xs text-fg-subtle">{hint}</div>}
    </div>
  );
}

export function UsageTab({ envId, bucketId }: { envId: string; bucketId: string }) {
  const q = useBucket(envId, bucketId);
  const b = q.data;
  const spring = useSpring("bouncy");
  const warn = useBucketSetting("ui.buckets.usage_warn");
  if (!b) return null;
  const used = b.usage?.bytes ?? 0;
  const pct = b.maxBytes ? Math.min(1, used / b.maxBytes) : 0;

  return (
    <div className="flex flex-col gap-4">
      <div className="rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex items-baseline justify-between font-mono text-xs tabular">
          <span>
            <span className="text-fg">{bytes(used, 1)}</span>
            <span className="text-fg-subtle">{b.maxBytes ? ` / ${bytes(b.maxBytes)}` : " · no max"}</span>
          </span>
          <span className="text-fg-subtle">{b.maxBytes ? `${Math.round(pct * 100)}%` : ""}</span>
        </div>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated bar; <meter> can't be animated this way */}
        <div className="mt-2 h-1.5 overflow-hidden rounded-full bg-surface-3" role="meter" aria-label="Space used" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(pct * 100)}>
          <motion.div className={pct > warn ? "h-full w-full origin-left rounded-full bg-danger" : "h-full w-full origin-left rounded-full bg-ram"} initial={false} animate={{ scaleX: b.maxBytes ? pct : 0 }} transition={spring} />
        </div>
        <div className="mt-2 h-4 truncate text-2xs text-fg-subtle">
          {b.maxBytes ? (pct > warn ? "Almost full: uploads fail with QuotaExceeded at the max. Raise it in Settings." : "Uploads past the max are refused, not truncated.") : "No max size: it grows with the storage. Set one in Settings to cap it."}
        </div>
      </div>
      <div className="grid grid-cols-2 gap-2">
        <Stat label="Objects" value={b.usage ? count(b.usage.objects) : "—"} />
        <Stat label="Unfinished multipart uploads" value={b.usage ? count(b.usage.multipartUploads ?? 0) : "—"} hint={b.usage?.multipartUploads ? "Their parts count towards the size" : undefined} />
      </div>
      <div className="flex items-center justify-between text-2xs text-fg-subtle">
        {b.usage ? (
          <Tip content={new Date(b.usage.measuredAt).toLocaleString()}>
            <span>Measured {ago(b.usage.measuredAt)}</span>
          </Tip>
        ) : (
          <span>Not measured yet</span>
        )}
        <Button size="xs" variant="ghost" icon={RefreshCw} onClick={() => refreshBuckets(envId)}>
          Refresh
        </Button>
      </div>
    </div>
  );
}
