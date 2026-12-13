// Monitor state glyphs and badges: always glyph + colour + text (WCAG 1.4.1).
import { BellOff, BellRing, CircleCheck, CirclePause, Hourglass, Undo2, UserCheck } from "lucide-react";
import { cn } from "@/lib/cn";
import { STATE_LABEL } from "./logic";
import type { AlertStateName, Severity } from "./types";

const glyph: Record<AlertStateName, { icon: typeof BellRing; cls: string }> = {
  firing: { icon: BellRing, cls: "bg-danger/14 text-danger" },
  resolving: { icon: Undo2, cls: "bg-building/14 text-building" },
  pending: { icon: Hourglass, cls: "bg-warning/14 text-warning" },
  ok: { icon: CircleCheck, cls: "bg-live/12 text-live" },
  paused: { icon: CirclePause, cls: "bg-white/[0.06] text-fg-muted" },
};

export const stateText: Record<AlertStateName, string> = { firing: "text-danger", resolving: "text-building", pending: "text-warning", ok: "text-live", paused: "text-fg-muted" };

export function StateGlyph({ state, className }: { state: AlertStateName; className?: string }) {
  const g = glyph[state];
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an icon tile, not an image file
    <span role="img" aria-label={STATE_LABEL[state]} title={STATE_LABEL[state]} className={cn("grid size-6 shrink-0 place-items-center rounded-xs transition-colors duration-[calc(200ms*var(--k-dur,1))]", g.cls, className)}>
      <g.icon size={13} strokeWidth={2.1} aria-hidden />
    </span>
  );
}

export function StatePill({ state }: { state: AlertStateName }) {
  const g = glyph[state];
  return (
    <span className={cn("inline-flex items-center gap-1 rounded-full px-2 text-2xs leading-5 font-medium", g.cls)}>
      <g.icon size={11} strokeWidth={2.2} aria-hidden />
      {STATE_LABEL[state]}
    </span>
  );
}

const sevCls: Record<Severity, string> = { critical: "text-danger", warning: "text-warning", info: "text-fg-muted" };
export function SeverityTag({ s }: { s: Severity | undefined }) {
  const v = s ?? "warning";
  return <span className={cn("text-2xs font-medium capitalize", sevCls[v])}>{v}</span>;
}

export function SilencedTag({ until }: { until: string }) {
  return (
    <span className="inline-flex items-center gap-1 rounded-full bg-white/[0.06] px-1.5 text-2xs leading-4 text-fg-muted" title={`Silenced until ${new Date(until).toLocaleString()}`}>
      <BellOff size={10} aria-hidden /> silenced
    </span>
  );
}

export function AckedTag() {
  return (
    <span className="inline-flex items-center gap-1 rounded-full bg-white/[0.06] px-1.5 text-2xs leading-4 text-fg-muted">
      <UserCheck size={10} aria-hidden /> acknowledged
    </span>
  );
}
