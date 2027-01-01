// The strip of a sleeping service (in its Deployments tab) or a paused one (above every tab): one row as tall as its small
// button. A sleeping one says only that, with the reason on hover, and has Start; a paused one
// has its reason in full (it wraps, it is never cut) and Resume. While a wake is under way there is nothing to press: the classic
// spinner, and what it waits for only where that takes long (its image, with a bar along
// the lower edge, or a machine with room; D373).
// A wake that failed says why and opens the deploy logs. It folds in and out, and
// between those, with a spring (a state change, not a load: nothing jumps on open).
import { useQuery } from "@tanstack/react-query";
import { CircleAlert, Moon, Pause, Play, ScrollText } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { CSSProperties, ReactNode } from "react";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { silentReason } from "@/lib/listen";
import { useReduce, useSpring } from "@/lib/motion";
import { pullActive, pullFraction } from "@/lib/pull-format";
import { isPausedAsleep, PAUSED_ASLEEP, wakeFailure, wakeStep } from "@/lib/wake";
import { usePull } from "@/live/pull";
import { placementApi } from "@/nodes/placement-api";
import { pk } from "@/nodes/placement-queries";
import { whereMemory } from "@/nodes/swap-logic";
import { AutoHeight } from "@/screens/authorize-parts";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { SpinnerClassic } from "@/ui/spinners";
import { Say } from "@/ui/tooltip";
import { openDeployment } from "../panel-store";
import { isResuming, isWaking, restOf } from "./logic";
import { resumeNow, wakeNow } from "./ops";

const LOOK = {
  sleeping: { tone: "var(--color-warning)", text: "text-sleeping", icon: <Moon size={14} strokeWidth={2} aria-hidden /> },
  waking: { tone: "var(--color-live)", text: "text-live", icon: <SpinnerClassic size={14} /> },
  failed: { tone: "var(--color-crashed)", text: "text-crashed", icon: <CircleAlert size={14} strokeWidth={2} aria-hidden /> },
  silent: { tone: "var(--color-warning)", text: "text-warning", icon: <CircleAlert size={14} strokeWidth={2} aria-hidden /> },
  paused: { tone: "var(--color-paused)", text: "text-paused", icon: <Pause size={14} strokeWidth={2} fill="currentColor" aria-hidden /> },
  resuming: { tone: "var(--color-paused)", text: "text-paused", icon: <SpinnerClassic size={14} /> },
};

function Strip({ show, look, lead, text, part = 0, inTab, children }: { show: boolean; look: keyof typeof LOOK; lead: ReactNode; text: string; part?: number; inTab?: boolean; children: ReactNode }) {
  const spring = useSpring("gentle");
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const { tone, text: color, icon } = LOOK[look];
  return (
    <AnimatePresence initial={false}>
      {show && (
        <motion.div
          initial={{ height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={{ height: 0, opacity: 0 }}
          transition={spring}
          data-strip
          tabIndex={-1}
          // The panel's gap below it is inside what folds: outside, the panel would jump by it when the strip comes and goes.
          className={cn("-mx-1 shrink-0 overflow-hidden px-1 outline-none", !inTab && "-mb-4")}
        >
          <div className="pb-4">
            <AutoHeight>
              <div
                style={{ "--tone": tone } as CSSProperties}
                className="relative flex items-start gap-2 overflow-hidden rounded-[10px] bg-[color-mix(in_oklab,var(--tone)_7%,var(--color-surface))] py-1 pr-1 pl-2.5 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--tone)_24%,transparent)] transition-[--tone] duration-[calc(300ms*var(--k-dur,1))]"
              >
                <span className={cn("grid h-6 w-3.5 shrink-0 place-items-center transition-colors duration-[calc(300ms*var(--k-dur,1))]", color)}>
                  <AnimatePresence initial={false} mode="popLayout">
                    <motion.span
                      key={look}
                      className="grid place-items-center"
                      initial={{ scale: 0.5, opacity: 0, rotate: reduce ? 0 : -30 }}
                      animate={{ scale: 1, opacity: 1, rotate: 0 }}
                      exit={{ scale: 0.5, opacity: 0 }}
                      transition={bouncy}
                    >
                      {icon}
                    </motion.span>
                  </AnimatePresence>
                </span>
                {/* The buttons go under the text where it would get too narrow to read; a failure is longer, so sooner. */}
                <div className="flex min-w-0 flex-1 flex-wrap items-start justify-end gap-x-2">
                  <p className={cn("min-w-0 flex-1 py-1 text-xs leading-4 break-words text-fg-muted tabular select-text", look === "failed" || look === "silent" ? "basis-72" : "basis-36")}>
                    {/* Only the state is announced: a pull's progress would talk without end. */}
                    <span aria-live="polite" className="font-medium text-fg">{lead}</span>
                    <SettingText text={text} />
                  </p>
                  <div className="flex shrink-0 gap-1">{children}</div>
                </div>
                <motion.span aria-hidden className="absolute inset-x-0 bottom-0 h-0.5 origin-left bg-live" initial={false} animate={{ scaleX: part, opacity: part ? 1 : 0 }} transition={spring} />
              </div>
            </AutoHeight>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** It runs, but nothing listens on its port (D400): what is wrong and how to fix it. It folds away by itself once the app answers. */
export function SilentBanner({ resource }: { resource: Resource }) {
  // Not `resource.status!` in the button: the React Compiler then reads the status unguarded, and one that was never deployed has none.
  const status = resource.status;
  const why = status?.restarting ? undefined : silentReason(status?.state, status?.message);
  return (
    <Strip show={!!why} look="silent" lead="Not answering" text={`: ${(why ?? "").replace(/^./, (c) => c.toLowerCase())}`}>
      {status && (
        <Button size="xs" variant="ghost" icon={ScrollText} aria-label="Open its logs" onClick={() => openDeployment(resource.id, status.deploymentId, "runtime")}>
          Logs
        </Button>
      )}
    </Strip>
  );
}

export function SleepBanner({ envId, resource }: { envId: string; resource: Resource }) {
  const bouncy = useSpring("bouncy");
  const status = resource.status;
  const waking = isWaking(resource);
  const pull = usePull(waking ? status?.deploymentId : undefined);
  const failed = !!wakeFailure(status?.state, status?.message);
  const paused = isPausedAsleep(status?.state, status?.message);
  const memory = whereMemory(useQuery({ queryKey: pk.swap(resource.id), queryFn: () => placementApi.swap(resource.id), enabled: paused, retry: false, refetchInterval: 60_000 }).data);
  return (
    <Strip
      inTab
      show={status?.state === "sleeping"}
      look={waking ? "waking" : failed ? "failed" : "sleeping"}
      lead={waking ? "Waking up…" : failed ? "Couldn't wake up" : <Say more={restOf(status?.message || "the next request or connection wakes it", paused ? PAUSED_ASLEEP : "Sleeping").replace(/^\W+(.)/, (_, c: string) => c.toUpperCase()) + (paused && memory ? ` ${memory}` : "")}>{paused ? PAUSED_ASLEEP : "Sleeping"}</Say>}
      text={waking ? ` ${wakeStep(status?.message, pull)}`.trimEnd() : failed ? `${restOf(status?.message, "Could not wake up")} The next request tries again.` : ""}
      part={pullActive(pull) ? (pullFraction(pull) ?? 0) : 0}
    >
      {failed && status && (
        <Button size="xs" variant="ghost" icon={ScrollText} aria-label="Open the deploy logs" onClick={() => openDeployment(resource.id, status.deploymentId, "runtime")}>
          Logs
        </Button>
      )}
      <AnimatePresence initial={false} mode="popLayout">
        {!waking && (
          <motion.span key="start" className="flex" initial={{ scale: 0.9, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.9, opacity: 0 }} transition={bouncy}>
            <Button
              size="xs"
              variant="primary"
              icon={Play}
              onClick={(e) => {
                e.currentTarget.closest<HTMLElement>("[data-strip]")?.focus(); // the button goes: the keyboard stays here
                void wakeNow(envId, resource.id);
              }}
            >
              {failed ? "Try again" : "Start"}
            </Button>
          </motion.span>
        )}
      </AnimatePresence>
    </Strip>
  );
}

/** A paused service's (or function's) strip: who paused it (the server's "Paused by …"), that new deploys stay paused, and Resume. */
export function PauseBanner({ envId, resource }: { envId: string; resource: Resource }) {
  const resuming = isResuming(resource);
  return (
    <Strip
      show={resource.status?.state === "paused"}
      look={resuming ? "resuming" : "paused"}
      lead={resuming ? "Resuming…" : "Paused"}
      text={resuming ? " It serves again once the health check passes." : `${restOf(resource.status?.message || "Paused by hand", "Paused")} New deploys stay paused until you resume.`}
    >
      <Button size="xs" variant="primary" disabled={resuming} onClick={() => resumeNow(envId, resource.id)}>
        Resume
      </Button>
    </Strip>
  );
}
