import { Moon, Pause } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { DeploymentState, Resource } from "@/api/types";
import { ago } from "@/lib/format";
import { isStarting, silentReason } from "@/lib/listen";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { pullStatusLabel } from "@/lib/pull-format";
import { isWakingMessage, wakeFailure, wakeLabel } from "@/lib/wake";
import { usePull } from "@/live/pull";
import { SpinnerClassic } from "./spinners";
import { Tip } from "./tooltip";

export type StateTone = "live" | "building" | "restarting" | "paused" | "sleeping" | "waiting" | "queued" | "crashed" | "old";
type S = DeploymentState | "unknown";

export function stateTone(state: S): StateTone {
  switch (state) {
    case "active":
      return "live";
    case "sleeping":
      return "sleeping";
    case "paused":
      return "paused";
    case "queued":
    case "waiting":
      return "queued";
    case "building":
    case "deploying":
      return "building";
    case "failed":
    case "crashed":
      return "crashed";
    default:
      return "old";
  }
}

const labels: Record<S, string> = {
  active: "Running",
  sleeping: "Sleeping",
  paused: "Paused",
  queued: "Queued…",
  waiting: "Waiting…",
  building: "Building…",
  deploying: "Deploying…",
  failed: "Failed",
  crashed: "Crashed",
  draining: "Draining…",
  removed: "Removed",
  skipped: "Skipped",
  cancelled: "Cancelled",
  unknown: "Unknown",
};

export function stateLabel(state: S): string {
  return labels[state] ?? state;
}

export const toneText: Record<StateTone, string> = {
  live: "text-live",
  building: "text-building",
  restarting: "text-restarting",
  paused: "text-paused",
  sleeping: "text-sleeping",
  waiting: "text-waiting",
  queued: "text-queued",
  crashed: "text-crashed",
  old: "text-old",
};
const toneBg: Record<StateTone, string> = {
  live: "bg-live",
  building: "bg-building",
  restarting: "bg-restarting",
  paused: "bg-paused",
  sleeping: "bg-sleeping",
  waiting: "bg-waiting",
  queued: "bg-queued",
  crashed: "bg-crashed",
  old: "bg-old",
};

export function StatusDot({ state, tone = stateTone(state), className }: { state: S; tone?: StateTone; className?: string }) {
  return (
    <span
      aria-hidden
      className={cn(
        "relative inline-block size-1.5 shrink-0 rounded-full transition-colors duration-[calc(300ms*var(--k-dur,1))]",
        toneBg[tone],
        state === "sleeping" && "opacity-60",
        className,
      )}
    />
  );
}

/** A dot (or the classic spinner while building) and the state label in the state colour. */
export function StatusLine({
  state,
  label,
  since,
  tone: toneOverride,
  className,
}: {
  state: S;
  label?: string;
  since?: string | number;
  /** Overrides the state's tone (a restart keeps state "active" but reads as building). */
  tone?: StateTone;
  className?: string;
}) {
  const tone = toneOverride ?? stateTone(state);
  return (
    <span className={cn("inline-flex min-w-0 items-baseline gap-1.5 font-mono text-2xs transition-colors duration-[calc(300ms*var(--k-dur,1))]", toneText[tone], className)}>
      <span className="on-cap grid size-3 shrink-0 place-items-center">
        {tone === "building" || tone === "restarting" || tone === "queued" ? (
          <SpinnerClassic size={12} />
        ) : state === "sleeping" ? (
          // Serverless: asleep, wakes on the next request.
          <Moon size={10} strokeWidth={2.4} aria-hidden className="k-rise" />
        ) : state === "paused" ? (
          // Stopped by hand: only Resume starts it.
          <Pause size={10} strokeWidth={2.4} fill="currentColor" aria-hidden className="k-rise" />
        ) : (
          <StatusDot state={state} tone={tone} />
        )}
      </span>
      <span className="truncate">{label ?? stateLabel(state)}</span>
      {since != null && <span className="shrink-0 text-fg-subtle">{ago(since)}</span>}
    </span>
  );
}

// ---------------------------------------------------------------- service status

/** What an active deployment shows instead of "Running" while nothing listens on its port (D400): yellow once that takes too long. */
export const listenLook = (state: string | undefined, message: string | undefined): { label: string; tone: StateTone } | undefined =>
  isStarting(state, message) ? { label: "Starting…", tone: "building" } : silentReason(state, message) ? { label: "Not answering", tone: "paused" } : undefined;

export interface ServiceStatusInfo {
  state: S;
  label: string;
  tone: StateTone;
  /** The newest deployment failed while an older one keeps serving. */
  lastDeployFailed: boolean;
  /** The serving deployment is being restarted (not a new deploy). */
  restarting: boolean;
}

/**
 * What a service card shows for its live status, from the server's flags. The
 * status is the serving deployment's when one serves (a failed newer deploy is
 * a flag, not "Crashed"), and a restart keeps state "active" but reads
 * "Restarting…" in the restarting tone (yellow).
 */
export function serviceStatus(status: Resource["status"] | undefined, notDeployedLabel = "Not deployed"): ServiceStatusInfo {
  if (!status) return { state: "unknown", label: notDeployedLabel, tone: "old", lastDeployFailed: false, restarting: false };
  const restarting = !!status.restarting;
  // Serverless: a sleeping deployment being woken (the server's "Waking up: …" message) reads as in progress.
  // Paused: the same while Resume waits for it to serve ("Resuming: …").
  const waking = isWakingMessage(status.state, status.message) || (status.state === "paused" && /^resuming/i.test(status.message ?? ""));
  const look = listenLook(status.state, status.message);
  return {
    state: status.state,
    // Failed because a dependency failed (D80): name it, so the card says which one to fix.
    label: restarting ? "Restarting…" : waking ? (status.state === "paused" ? "Resuming…" : wakeLabel(status.message, undefined)) : wakeFailure(status.state, status.message) ? "Couldn't wake up" : status.state === "failed" && status.blockedBy ? `${status.blockedBy} failed` : (look?.label ?? stateLabel(status.state)),
    tone: restarting ? "restarting" : waking ? "building" : wakeFailure(status.state, status.message) ? "crashed" : (look?.tone ?? stateTone(status.state)),
    lastDeployFailed: !!status.lastDeployFailed,
    restarting,
  };
}

/**
 * The status line of a service plus, when its newest deploy failed while an
 * older one serves, a small red "Last deploy failed" pill floating just above
 * the line (absolutely placed: it never moves the line or the card; leave ~18px
 * free above). Hover the pill for the server's message.
 */
export function ServiceStatus({
  status,
  className,
  notDeployedLabel,
  problem,
  waits,
}: {
  status: Resource["status"] | undefined;
  className?: string;
  notDeployedLabel?: string;
  /** What its router can't serve (D78): shown as a "Not reachable" pill when no failed deploy is. */
  problem?: string;
  /** It waits for a machine that does not answer: only "Waiting", in orange, and why on hover. Or its data moves (D356): a pill.
   *  Either is said in place of the route problem, which it causes. */
  waits?: { kind: "moving" | "waits"; label: string; tip: string; status?: string; /** Nothing of it runs yet: also said while it is being deployed. */ held?: boolean };
}) {
  const known = serviceStatus(status, notDeployedLabel);
  const waiting = waits?.kind === "waits" && (["live", "sleeping", "crashed"].includes(known.tone) || (!!waits.held && known.tone === "building"));
  const s: ServiceStatusInfo = waiting
    ? { ...known, state: "unknown", label: waits.label, tone: "waiting" }
    : waits?.status && (known.tone === "live" || known.tone === "sleeping")
      ? { ...known, state: "unknown", label: waits.status, tone: "old" }
      : known;
  // While its image is pulled: "Pulling 42%" instead of "Deploying…" (D83) or "Waking…" (D373); "Sending 42%" while it comes from the machine that built it (D412).
  const pulling = pullStatusLabel(usePull(status?.state === "deploying" || status?.state === "building" || isWakingMessage(status?.state, status?.message) ? status?.deploymentId : undefined));
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const pill: { key: string; label: string; tip: string; calm?: boolean } | null = s.lastDeployFailed
    ? { key: "failed", label: "Last deploy failed", tip: status?.message || "The newest deployment failed; the previous one is still serving." }
    : waits?.kind === "moving"
      ? { key: "moving", label: waits.label, tip: waits.tip, calm: true }
      : problem && !waits
        ? { key: "route", label: "Not reachable", tip: problem }
        : null;
  return (
    <span className="relative inline-flex max-w-full min-w-0" title={listenLook(status?.state, status?.message) && status?.message}>
      <AnimatePresence initial={false}>
        {pill && (
          <motion.span
            key={pill.key}
            initial={{ opacity: 0, scale: reduce ? 1 : 0.6, y: reduce ? 0 : 4 }}
            animate={{ opacity: 1, scale: 1, y: 0, transition: spring }}
            exit={{ opacity: 0, scale: reduce ? 1 : 0.8, transition: { duration: 0.12 } }}
            style={{ transformOrigin: "left bottom" }}
            className="absolute bottom-full left-0 mb-1 flex w-max"
          >
            <Tip content={pill.tip}>
              <span
                className={cn(
                  "inline-flex h-4 max-w-full items-center gap-1 truncate rounded-full pr-1.5 pl-1 font-sans text-2xs leading-4 font-medium whitespace-nowrap",
                  pill.calm
                    ? "bg-warning/12 text-warning shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_25%,transparent)]"
                    : "bg-crashed/12 text-crashed shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_25%,transparent)]",
                )}
              >
                <span aria-hidden className="size-1.5 shrink-0 rounded-full bg-current" />
                {pill.label}
              </span>
            </Tip>
          </motion.span>
        )}
      </AnimatePresence>
      <Tip content={waits?.tip} disabled={!waiting}>
        <span className="inline-flex min-w-0">
          <StatusLine state={s.state} label={pulling ?? s.label} tone={s.tone} className={cn("tabular", className)} />
          {waiting && <span className="sr-only">. {waits.tip}</span>}
        </span>
      </Tip>
    </span>
  );
}
