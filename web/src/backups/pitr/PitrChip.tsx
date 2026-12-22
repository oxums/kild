// "Protected to the second": green while the archive keeps up, amber with what,
// why and how to fix it when it doesn't, neutral while the database sleeps or
// is stopped (nothing is written then, so nothing is missing). Hidden when off.
import { AnimatePresence, motion } from "motion/react";
import { useId } from "react";
import { localZone } from "@/gates/time";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Tip } from "@/ui/tooltip";
import type { Subject } from "../logic";
import { useNow } from "../parts";
import { openBackups } from "../store";
import type { PitrStatus } from "./api";
import { chipOf, type ChipTone } from "./logic";
import { usePitr } from "./queries";

const tones: Record<ChipTone, string> = { ok: "bg-live/12 text-live", warn: "bg-warning/15 text-warning", idle: "bg-tint/[0.07] text-fg-muted" };
const cls = "inline-flex h-5 shrink-0 items-center gap-1.5 rounded-full px-2 text-2xs font-medium whitespace-nowrap transition-[background-color,color] duration-200";

export function PitrChip({ status, onClick }: { status: PitrStatus | undefined; onClick?: () => void }) {
  const spring = useSpring("bouncy");
  const tipId = useId();
  const c = chipOf(status, localZone(), useNow());
  const inner = c && (
    <>
      <span className="size-1.5 rounded-full bg-current" aria-hidden />
      {c.label}
    </>
  );
  return (
    <AnimatePresence initial={false}>
      {c && (
        <motion.span key="chip" initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.95 }} transition={spring} className="inline-flex shrink-0">
          <Tip content={c.tip}>
            {onClick ? (
              <button type="button" onClick={onClick} data-tone={c.tone} aria-describedby={tipId} className={cn(cls, tones[c.tone], "k-ring active:scale-[0.97]")}>
                {inner}
              </button>
            ) : (
              <span data-tone={c.tone} className={cn(cls, tones[c.tone])}>
                {inner}
              </span>
            )}
          </Tip>
          {onClick && (
            <span id={tipId} hidden>
              {c.tip}
            </span>
          )}
        </motion.span>
      )}
    </AnimatePresence>
  );
}

/** In a database's header: opens its backups. */
export function DatabasePitrChip({ subject }: { subject: Subject }) {
  return <PitrChip status={usePitr(subject.envId, subject.resourceId).data} onClick={() => openBackups(subject.envId, subject)} />;
}
