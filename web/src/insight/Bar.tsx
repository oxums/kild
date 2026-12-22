// The bar of one resource of a node (Capacity and Settings, Nodes): capacity
// is the track, with promised, limits, reserved and real use layered on it. A
// bar past 100% is drawn as such: the track rescales and a 100% tick stays.
import { motion } from "motion/react";
import type { ReactNode } from "react";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Tip } from "@/ui/tooltip";
import type { InsightDim } from "./api";
import { barScale, barWidth } from "./logic";

const fmt = { cpu: (v: number) => `${+v.toFixed(2)} vCPU`, memory: bytes, disk: bytes };

/** `text` and `tip` replace the wording where limits are not known (a node reports use only). */
export function Bar({ label, d, kind, text, tip }: { label: string; d: InsightDim; kind: keyof typeof fmt; text?: string; tip?: ReactNode }) {
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const scale = barScale(d);
  const over = scale > 100;
  const f = fmt[kind];
  const seg = (pct: number, cls: string, key: string) => (
    <motion.span
      key={key}
      className={`absolute inset-y-0 left-0 rounded-full ${cls}`}
      initial={reduce ? false : { width: 0 }}
      animate={{ width: barWidth(pct, scale) }}
      transition={spring}
    />
  );
  return (
    <div className="flex flex-col gap-1">
      <div className="flex h-4 items-baseline justify-between text-xs">
        <span className="text-fg-muted">{label}</span>
        <span className="font-mono tabular-nums text-fg-muted">
          {text ??
            (d.known ? (
              <>
                <span className="text-fg">{f(d.used)}</span> used · {f(d.limits)} limits · {f(d.capacity)}
              </>
            ) : (
              "size unknown"
            ))}
        </span>
      </div>
      <Tip
        content={
          tip ?? (
            <span className="flex flex-col gap-0.5 tabular-nums">
              <span>Used {f(d.used)} ({d.usedPct.toFixed(0)}%)</span>
              <span>Limits {f(d.limits)} ({d.limitsPct.toFixed(0)}%)</span>
              {kind === "memory" && <span>Reserved {f(d.reserved)} ({d.reservedPct.toFixed(0)}%)</span>}
              <span>Promised {f(d.committed)} ({d.committedPct.toFixed(0)}%)</span>
              {d.unlimited > 0 && <span className="text-warning">{d.unlimited} without a limit: they can use it all</span>}
              {over && <span className="text-danger">Overcommitted: more is promised than the node has</span>}
            </span>
          )
        }
      >
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- stacked segments (committed, limits, reserved, used) that a <meter> cannot draw */}
        <div className="relative h-2 overflow-hidden rounded-full bg-tint/[0.06]" role="meter" aria-label={label} aria-valuenow={Math.round(d.committedPct)} aria-valuemin={0} aria-valuemax={100}>
          {seg(d.committedPct, over ? "bg-danger/30" : "bg-tint/[0.12]", "committed")}
          {seg(d.limitsPct, over ? "bg-danger/45" : "bg-accent/30", "limits")}
          {kind === "memory" && seg(d.reservedPct, "bg-accent/55", "reserved")}
          {seg(d.usedPct, "bg-accent", "used")}
          {over && <span aria-hidden className="absolute inset-y-0 w-px bg-fg" style={{ left: barWidth(100, scale) }} />}
        </div>
      </Tip>
    </div>
  );
}
