// A sleeping service's panel shows this strip above its tabs: the moon, why it
// sleeps (the server's message) and Wake now as the primary action. While a
// wake is under way it reads "Waking up…" with the classic spinner, the step it is in
// and, while its image is pulled, a bar along its lower edge (D373). A wake that failed
// says why and opens the deploy logs. It folds
// in and out with a spring (a state change, not a load: nothing jumps on open).
import { CircleAlert, Moon, Pause, Play, ScrollText, Sun } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { Resource } from "@/api/types";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { pullActive, pullFraction } from "@/lib/pull-format";
import { wakeFailure, wakeStep } from "@/lib/wake";
import { usePull } from "@/live/pull";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { SpinnerClassic } from "@/ui/spinners";
import { openDeployment } from "../panel-store";
import { isResuming, isWaking } from "./logic";
import { resumeNow, wakeNow } from "./ops";

export function SleepBanner({ envId, resource }: { envId: string; resource: Resource }) {
  const sleeping = resource.status?.state === "sleeping";
  const waking = isWaking(resource);
  const pull = usePull(waking ? resource.status?.deploymentId : undefined);
  const failure = wakeFailure(resource.status?.state, resource.status?.message);
  const look = waking ? "waking" : failure ? "failed" : "moon";
  const spring = useSpring("gentle");
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  // "Sleeping: no traffic for 10m0s. …" → "No traffic for 10m0s. …"; "Sleeping (put to sleep by hand). …" → "Put to sleep by hand. …"
  const message =
    resource.status?.message
      ?.replace(/^Sleeping:\s*/i, "")
      .replace(/^Sleeping \((.+?)\)\.?\s*/i, "$1. ")
      .replace(/^./, (c) => c.toUpperCase()) || "The next request or TCP connection wakes it.";
  const line = waking ? wakeStep(resource.status?.message, pull) : failure ? "The next request tries again." : message;
  const part = pullActive(pull) ? (pullFraction(pull) ?? 0) : 0;
  return (
    <AnimatePresence initial={false}>
      {sleeping && (
        <motion.div
          key="sleep"
          initial={{ height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={{ height: 0, opacity: 0 }}
          transition={spring}
          className="-mx-1 shrink-0 overflow-hidden px-1"
        >
          <div
            className={cn(
              "relative mb-0.5 overflow-hidden rounded-[12px] px-3 py-2.5 transition-[background-color,box-shadow] duration-200",
              look === "failed"
                ? "bg-[color-mix(in_oklab,var(--color-crashed)_7%,var(--color-surface))] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_26%,transparent)]"
                : "bg-[color-mix(in_oklab,var(--color-live)_7%,var(--color-surface))] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_22%,transparent)]",
            )}
          >
            <div className="flex items-center gap-3">
              <span className={cn("grid size-7 shrink-0 place-items-center rounded-full transition-colors duration-200", look === "failed" ? "bg-crashed/12 text-crashed" : "bg-live/12 text-live")}>
                <AnimatePresence initial={false} mode="popLayout">
                  <motion.span
                    key={look}
                    className="grid place-items-center"
                    initial={{ scale: 0.5, opacity: 0, rotate: reduce ? 0 : -30 }}
                    animate={{ scale: 1, opacity: 1, rotate: 0 }}
                    exit={{ scale: 0.5, opacity: 0 }}
                    transition={bouncy}
                  >
                    {waking ? <SpinnerClassic size={14} /> : failure ? <CircleAlert size={14} strokeWidth={2} aria-hidden /> : <Moon size={14} strokeWidth={2} aria-hidden />}
                  </motion.span>
                </AnimatePresence>
              </span>
              <div className="min-w-0 flex-1">
                <div aria-live="polite" className="text-[13px] leading-5 font-medium text-fg">
                  {waking ? "Waking up…" : failure ? "Couldn't wake up" : "Sleeping"}
                </div>
                <div className="truncate text-xs leading-4 text-fg-muted tabular" title={waking || failure ? line : resource.status?.message}>
                  {line}
                </div>
              </div>
              {failure && resource.status && (
                <Button size="sm" variant="ghost" icon={ScrollText} aria-label="Open the deploy logs" onClick={() => openDeployment(resource.id, resource.status!.deploymentId, "runtime")}>
                  Logs
                </Button>
              )}
              {/* Not disabled while waking: a second wake joins the same one on the server (wakeOnce), and the busy state blocks double clicks. */}
              <Button size="sm" variant="primary" icon={Sun} onClick={() => wakeNow(envId, resource.id)}>
                {failure ? "Try again" : "Wake now"}
              </Button>
            </div>
            <Reveal show={!!failure}>
              <p className="pt-2 pl-10 text-xs leading-[18px] text-pretty break-words text-fg-muted select-text">{failure && <SettingText text={failure} />}</p>
            </Reveal>
            <motion.span
              aria-hidden
              className="absolute inset-x-0 bottom-0 h-0.5 origin-left bg-live"
              initial={false}
              animate={{ scaleX: part, opacity: part ? 1 : 0 }}
              transition={spring}
            />
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/**
 * A paused service's (or function's) strip: the same shape as the sleep one, in
 * the paused yellow. Who paused it (the server's "Paused by …"), that new deploys
 * stay paused, and Resume as the primary action; "Resuming…" with the classic
 * spinner while it starts.
 */
export function PauseBanner({ envId, resource }: { envId: string; resource: Resource }) {
  const paused = resource.status?.state === "paused";
  const resuming = isResuming(resource);
  const spring = useSpring("gentle");
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const message = resource.status?.message?.replace(/\.?\s*$/, ".") || "Paused by hand.";
  return (
    <AnimatePresence initial={false}>
      {paused && (
        <motion.div
          key="pause"
          initial={{ height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={{ height: 0, opacity: 0 }}
          transition={spring}
          className="-mx-1 shrink-0 overflow-hidden px-1"
        >
          <div className="mb-0.5 flex items-center gap-3 rounded-[12px] bg-[color-mix(in_oklab,var(--color-paused)_7%,var(--color-surface))] px-3 py-2.5 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-paused)_24%,transparent)]">
            <span className="grid size-7 shrink-0 place-items-center rounded-full bg-paused/12 text-paused">
              <AnimatePresence initial={false} mode="popLayout">
                <motion.span
                  key={resuming ? "resuming" : "pause"}
                  className="grid place-items-center"
                  initial={{ scale: 0.5, opacity: 0, rotate: reduce ? 0 : -30 }}
                  animate={{ scale: 1, opacity: 1, rotate: 0 }}
                  exit={{ scale: 0.5, opacity: 0 }}
                  transition={bouncy}
                >
                  {resuming ? <SpinnerClassic size={14} /> : <Pause size={14} strokeWidth={2} fill="currentColor" aria-hidden />}
                </motion.span>
              </AnimatePresence>
            </span>
            <div className="min-w-0 flex-1">
              <div className="text-[13px] leading-5 font-medium text-fg">{resuming ? "Resuming…" : "Paused"}</div>
              <div className="truncate text-xs leading-4 text-fg-muted" title={resource.status?.message}>
                {resuming ? "Starting its replicas; it serves again once the health check passes." : `${message} New deploys stay paused until you resume.`}
              </div>
            </div>
            <Button size="sm" variant="primary" icon={Play} disabled={resuming} onClick={() => resumeNow(envId, resource.id)}>
              Resume
            </Button>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}
