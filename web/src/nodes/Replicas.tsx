// Which machine each replica of a deployment is on (D356), with "Why here?":
// the reason, then every machine that was looked at with its own. Also the
// small mark of a replica, and the row of them a canvas card shows.
//
// Research: Nomad's placement metrics (nodes looked at and filtered, a reason
// per node: developer.hashicorp.com/nomad/commands/alloc/status) and Carbon's
// status indicators (two of colour, shape and symbol, never colour alone:
// carbondesignsystem.com/patterns/status-indicator-pattern).
import { Popover } from "@base-ui/react/popover";
import { Check, CircleQuestionMark, Lightbulb, Minus, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useNow } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { popupClass } from "@/screens/doctor-parts";
import { Hold } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { forGpu, WAITS_FOR_GPU } from "@/gpu/logic";
import { clock } from "./logic";
import { sentence } from "./parts";
import type { ReplicaPlace } from "./placement-api";
import { cardDots, countdown, dotsText, firstSentence, helps, replicaPlace } from "./placement-logic";
import { useDeploymentPlaces, usePlacesPending } from "./placement-queries";

/** A disc runs, a ring waits for a machine, a diamond is on one that does not answer. */
export function ReplicaMark({ state, size = 6 }: { state: ReplicaPlace["state"]; size?: number }) {
  return (
    <span
      aria-hidden
      className={cn("block shrink-0 transition-[border-radius,rotate,background-color,box-shadow] duration-[calc(240ms*var(--k-dur,1))]", state === "placed" ? "rounded-full bg-live" : state === "waiting" ? "rounded-full shadow-[inset_0_0_0_1.5px_var(--color-warning)]" : "rotate-45 rounded-[1px] bg-warning")}
      style={{ width: size, height: size }}
    />
  );
}

/**
 * One mark per replica on a card, only when they say something (cardDots).
 * They grow from the right end, so a mark that comes or goes moves no other.
 */
export function NodeDots({ replicas, className }: { replicas: readonly ReplicaPlace[]; className?: string }) {
  const dots = cardDots(replicas);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const small = { scale: reduce ? 1 : 0.2, opacity: 0 };
  return (
    <AnimatePresence initial={false}>
      {dots.length > 0 && (
        <motion.span key="dots" exit={{ opacity: 0 }} className={cn("flex", className)}>
          <Tip content={dotsText(replicas)}>
            {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a row of marks that spring in and out; not an image file */}
            <span role="img" aria-label={dotsText(replicas)} className="flex flex-row-reverse gap-[3px] py-1 pl-1">
              <AnimatePresence initial={false}>
                {dots.map((d) => (
                  <motion.span key={d.replica} initial={small} animate={{ scale: 1, opacity: 1 }} exit={small} transition={spring}>
                    <ReplicaMark state={d.state} />
                  </motion.span>
                ))}
              </AnimatePresence>
            </span>
          </Tip>
        </motion.span>
      )}
    </AnimatePresence>
  );
}

/** The replicas of a deployment and where they are. Nothing with one machine, or once it ended. */
export function DeploymentReplicas({ envId, deploymentId }: { envId: string; deploymentId: string }) {
  const replicas = useDeploymentPlaces(envId, deploymentId);
  const pending = usePlacesPending(envId);
  if (!replicas.length) return pending ? <Hold /> : null;
  return (
    <section aria-label="Replicas" className="flex flex-col gap-1.5">
      <h3 className="text-xs font-medium text-fg-muted">
        Replicas <span className="tabular font-mono text-fg-subtle">{replicas.length}</span>
      </h3>
      <ReplicaList replicas={replicas} />
    </section>
  );
}

export function ReplicaList({ replicas }: { replicas: readonly ReplicaPlace[] }) {
  return (
    <ul className="mb-px flex flex-col rounded-md bg-surface-2/60 px-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
      {[...replicas]
        .sort((a, b) => a.replica - b.replica)
        .map((r) => (
          <li key={r.replica} className="flex min-h-11 items-center gap-3 py-1.5 not-first:border-t not-first:border-line/60">
            <ReplicaMark state={r.state} size={8} />
            <span className="min-w-0 flex-1">
              <span className="flex min-w-0 items-baseline gap-2 text-[13px] leading-[18px]">
                <span className="truncate text-fg">{r.state === "waiting" ? (forGpu(r.reason) ? WAITS_FOR_GPU : "Waits for a node") : replicaPlace(r)}</span>
                {r.region && <span className="shrink-0 text-2xs text-fg-subtle">{r.region}</span>}
              </span>
              <span className="block text-2xs leading-4 text-pretty text-fg-subtle">
                {/* Its own number, from 0, as in the shell, the dashboards and the API. */}
                Replica {r.replica}
                {r.state === "waiting" && `. ${firstSentence(sentence(r.reason))}`}
                {r.state === "unreachable" && <Silent r={r} />}
                {r.state === "placed" && r.movedFrom && `, moved from ${r.movedFrom}`}
              </span>
            </span>
            <WhyHere r={r} />
          </li>
        ))}
    </ul>
  );
}

/** Since when its machine is silent, and the time left until it starts on another one. Fixed digits: only they change. */
function Silent({ r }: { r: ReplicaPlace }) {
  const now = useNow(1000);
  const left = countdown(r.replacedAt, now);
  return (
    <span className="text-warning">
      . Does not answer since {clock(r.goneSince, now)}.{" "}
      {!r.replacedAt ? (
        "Its data is there, so it starts nowhere else by itself."
      ) : left ? (
        <>
          Starts elsewhere in <span className="tabular font-mono">{left}</span>
        </>
      ) : (
        "Starts elsewhere now"
      )}
    </span>
  );
}

function WhyHere({ r }: { r: ReplicaPlace }) {
  const waits = r.state === "waiting";
  const title = waits ? "Why does it wait?" : "Why here?";
  const now = useNow();
  return (
    <Popover.Root>
      <Popover.Trigger
        aria-label={`${title} Replica ${r.replica}`}
        className="inline-flex h-6 shrink-0 cursor-pointer items-center gap-1 rounded-xs px-1.5 text-2xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.97] data-popup-open:bg-tint/[0.06] data-popup-open:text-fg k-ring"
      >
        <CircleQuestionMark size={12} aria-hidden /> {waits ? "Why?" : title}
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="end" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup className={cn(popupClass, "flex max-h-[min(420px,var(--available-height))] w-[min(340px,calc(100vw-24px))] flex-col gap-2 overflow-y-auto text-xs")}>
            <Popover.Title className="text-[13px] font-medium text-fg">{title}</Popover.Title>
            <Popover.Description className="text-pretty text-fg-muted select-text">
              {waits ? firstSentence(sentence(r.reason)) : sentence(r.reason)}
              {r.at && !waits && <span className="text-fg-subtle"> Decided at {clock(r.at, now)}.</span>}
            </Popover.Description>
            {waits && (
              <ul aria-label="What would help" className="flex flex-col gap-1 rounded-md bg-accent/[0.08] px-2.5 py-2">
                {helps(r.looked).map((h) => (
                  <li key={h} className="flex gap-1.5 text-pretty text-fg">
                    <Lightbulb size={12} aria-hidden className="mt-0.5 shrink-0 text-accent" />
                    {h}
                  </li>
                ))}
              </ul>
            )}
            {r.looked.length > 0 && (
              <>
                <h4 className="pt-1 text-2xs font-medium text-fg-subtle">Nodes that were looked at</h4>
                <ul className="flex flex-col gap-1.5">
                  {r.looked.map((l) => {
                    const here = !!r.node && l.node === r.node;
                    const Icon = here ? Check : l.ok ? Minus : X;
                    return (
                      <li key={l.node} className="flex gap-2">
                        <Icon size={12} strokeWidth={2.4} aria-hidden className={cn("mt-0.5 shrink-0", here ? "text-live" : "text-fg-subtle")} />
                        <span className="min-w-0 flex-1 text-pretty">
                          <span className={here ? "font-medium text-fg" : "text-fg"}>{l.node === "server" ? "server" : l.name}</span>
                          {l.region && <span className="text-fg-subtle"> · {l.region}</span>}
                          <span className="block text-2xs leading-4 text-fg-muted select-text">{sentence(l.reason)}</span>
                        </span>
                      </li>
                    );
                  })}
                </ul>
              </>
            )}
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}
