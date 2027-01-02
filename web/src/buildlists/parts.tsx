// The line that says where the next build runs, with "Why here?": the reason,
// and every machine with its own. It keeps its height while the answer changes.
//
// Research: Nomad's alloc status (nodes evaluated, filtered and scored, one
// reason each), GitLab's issue 389609 (a job that waits should name what does
// not fit, not "no runner").
import { Popover } from "@base-ui/react/popover";
import { Check, CircleQuestionMark, Hammer, Minus, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { titleOf } from "@/nodes/mesh-logic";
import { sentence } from "@/nodes/parts";
import type { Look } from "@/nodes/placement-api";
import { popupClass } from "@/screens/doctor-parts";
import { errText } from "@/traces/http";
import { useBuildWhy, type BuildWhere } from "./api";
import { timesText } from "./logic";

export function WhereLine({ where: w, error, busy, className }: { where?: BuildWhere; error?: unknown; /** A newer answer is on its way. */ busy?: boolean; className?: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const bad = !!error || (w && !w.node && !w.waits && !w.noBuild);
  const text = error ? errText(error) : w ? w.noBuild || w.line : "";
  const Icon = bad ? TriangleAlert : Hammer;
  const shift = (y: number) => ({ opacity: 0, y: reduce ? 0 : y });
  return (
    <div className={cn("flex min-h-12 items-start gap-2 rounded-md bg-surface-2/60 px-3 py-2 text-xs shadow-[inset_0_0_0_1px_var(--color-line)]", className)} aria-busy={busy || undefined}>
      <Icon size={13} aria-hidden className={cn("mt-0.5 shrink-0 transition-colors duration-150", bad ? "text-warning" : "text-fg-subtle")} />
      <output className="relative block min-w-0 flex-1">
        <AnimatePresence mode="popLayout" initial={false}>
          <motion.span key={text + (w?.reason ?? "")} className="block" initial={shift(4)} animate={{ opacity: busy ? 0.6 : 1, y: 0 }} exit={shift(-4)} transition={spring}>
            <span className="block text-pretty text-fg">{text || "Looking at the machines"}</span>
            {!error && w && !w.noBuild && (
              <span className="block text-2xs leading-4 text-pretty text-fg-subtle">
                {w.reason}
                {timesText(w) && <span className="tabular"> Last: {timesText(w)}.</span>}
              </span>
            )}
          </motion.span>
        </AnimatePresence>
      </output>
      {!error && w && w.looked.length > 1 && <WhyHere title={w.node && !w.waits ? "Why here?" : "Why?"} reason={w.reason} looked={w.looked} node={w.node} />}
    </div>
  );
}

export function WhyHere({ title, reason, looked, node }: { title: string; reason: string; looked: readonly Look[]; node?: string }) {
  return (
    <Popover.Root>
      <Popover.Trigger className="-my-0.5 inline-flex h-6 shrink-0 cursor-pointer items-center gap-1 rounded-xs px-1.5 text-2xs text-fg-subtle outline-none transition-[background-color,color,scale] duration-150 ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.97] data-popup-open:bg-tint/[0.06] data-popup-open:text-fg k-ring">
        <CircleQuestionMark size={12} aria-hidden /> {title}
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="end" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup className={cn(popupClass, "flex max-h-[min(420px,var(--available-height))] w-[min(340px,calc(100vw-24px))] flex-col gap-2 overflow-y-auto text-xs")}>
            <Popover.Title className="text-[13px] font-medium text-fg">{title}</Popover.Title>
            <Popover.Description className="text-pretty text-fg-muted select-text">{reason}</Popover.Description>
            <Looked looked={looked} node={node} />
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

/** "Why here?" beside the machine a deployment was built on. Nothing where only one machine could. */
export function BuiltWhy({ deploymentId, node }: { deploymentId: string; node?: string }) {
  const why = useBuildWhy(deploymentId, node).data;
  if (!why || why.looked.length < 2) return null;
  return <WhyHere title="Why here?" reason={why.list ? `${sentence(why.reason)} By the build list ${why.list}` : why.reason} looked={why.looked} node={node} />;
}

/** Every machine that was looked at, and why it was taken or not. */
export function Looked({ looked, node }: { looked: readonly Look[]; node?: string }) {
  return (
    <ul aria-label="Machines that were looked at" className="flex flex-col gap-1.5">
      {looked.map((l) => {
        const here = !!node && l.node === node;
        const Icon = here ? Check : l.ok ? Minus : X;
        return (
          <li key={l.node} className="flex gap-2">
            <Icon size={12} strokeWidth={2.4} aria-hidden className={cn("mt-0.5 shrink-0", here ? "text-live" : "text-fg-subtle")} />
            <span className="min-w-0 flex-1 text-pretty">
              <span className={here ? "font-medium text-fg" : "text-fg"}>{titleOf(l.node, l.name)}</span>
              <span className="block text-2xs leading-4 text-fg-muted select-text">{sentence(l.reason)}</span>
            </span>
          </li>
        );
      })}
    </ul>
  );
}
