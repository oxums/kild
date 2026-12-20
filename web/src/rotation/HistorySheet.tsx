// A variable's rotations, newest first (D205): state, trigger, who, when and
// how long, each opening its step log. Live: rotation.updated refreshes it.
// The row menu has Show steps, Open progress (a running one), Copy run id.
import { useQueryClient } from "@tanstack/react-query";
import { ChevronRight, Copy, History, ListTree, RotateCw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { ErrorNote } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { useRuns, type RunView, type StepLog } from "./api";
import { isActive, runDuration, STATE_LABEL } from "./logic";
import { closeRotation, openRotation, type RotationRequest } from "./store";

const chip: Record<RunView["state"], string> = {
  running: "bg-building/15 text-building",
  waiting: "bg-warning/15 text-warning",
  succeeded: "bg-live/15 text-live",
  failed: "bg-danger/15 text-danger",
  "rolled-back": "bg-danger/10 text-danger",
  cancelled: "bg-tint/[0.08] text-fg-subtle",
};

const logTone: Record<StepLog["state"], string> = { done: "text-live", failed: "text-danger", waiting: "text-warning", info: "text-fg-subtle" };

const clock = (iso: string) => new Date(iso).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });

export function HistorySheet({ req, open }: { req: RotationRequest; open: boolean }) {
  const runs = useRuns(req, open);
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && closeRotation()}
      title={`Rotations of ${req.name}`}
      description={req.ownerName === "shared" ? "A shared variable of the environment" : req.ownerName}
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={closeRotation}>
            Close
          </Button>
          <Button size="sm" variant="primary" icon={RotateCw} onClick={() => openRotation({ ...req, view: "rotate" })}>
            Rotate now…
          </Button>
        </>
      }
    >
      {runs.isPending ? (
        <div className="flex flex-col gap-1.5">
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-11 rounded-sm" />
          ))}
        </div>
      ) : runs.error ? (
        <ErrorNote text={errorText(runs.error)} />
      ) : !runs.data.length ? (
        <EmptyState icon={History} title="Never rotated" body="Rotations started by hand or by a schedule show here, with every step they took." />
      ) : (
        <ul className="flex flex-col gap-0.5">
          <AnimatePresence initial={false}>
            {runs.data.map((r, i) => (
              <RunRow key={r.id} run={r} req={req} first={i === 0} />
            ))}
          </AnimatePresence>
        </ul>
      )}
    </Sheet>
  );
}

function RunRow({ run: r, req, first }: { run: RunView; req: RotationRequest; first: boolean }) {
  const [open, setOpen] = useState(first && isActive(r));
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const me = useQueryClient().getQueryData<Session | null>(qk.session)?.user.id;
  const who = r.by === "system" || !r.by ? "Kild" : r.by === me ? "you" : r.by;
  const menu = useContextMenu(() => [
    { kind: "item", label: open ? "Hide steps" : "Show steps", icon: ListTree, onSelect: () => setOpen((o) => !o) },
    { kind: "item", label: "Open progress", icon: RotateCw, disabled: isActive(r) ? false : "Only a running rotation has live progress", onSelect: () => openRotation({ ...req, view: "rotate" }) },
    { kind: "separator" },
    { kind: "item", label: "Copy run id", icon: Copy, onSelect: () => void copy(r.id, "run id") },
  ]);
  return (
    <motion.li
      layout="position"
      initial={{ opacity: 0, y: reduce ? 0 : -6 }}
      animate={{ opacity: 1, y: 0 }}
      exit={{ opacity: 0, transition: { duration: 0.12 } }}
      transition={spring}
      onContextMenu={menu}
      className="rounded-sm"
    >
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
        className="k-ring flex h-11 w-full items-center gap-2.5 rounded-sm px-2 text-left outline-none transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.04] active:scale-[0.99]"
      >
        <ChevronRight size={13} className={cn("shrink-0 text-fg-subtle transition-transform duration-200 ease-out", open && "rotate-90")} aria-hidden />
        <span className={cn("inline-flex h-5 w-[86px] shrink-0 items-center justify-center gap-1 rounded-full text-[11px] font-medium", chip[r.state])}>
          {isActive(r) && <SpinnerClassic size={10} />}
          {STATE_LABEL[r.state]}
        </span>
        <span className="min-w-0 flex-1 truncate text-[13px] text-fg">
          {r.trigger === "schedule" ? "By its schedule" : `By ${who}`}
          <span className="text-fg-subtle"> · {r.rotator}</span>
        </span>
        <span className="tabular shrink-0 font-mono text-2xs text-fg-subtle" title={clock(r.createdAt)}>
          {ago(r.createdAt)}
        </span>
        <span className="tabular w-14 shrink-0 text-right font-mono text-2xs text-fg-subtle">{runDuration(r)}</span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-1 pt-1 pr-2 pb-2.5 pl-8">
              {r.error && <p className="text-2xs text-pretty text-danger">{r.error}</p>}
              {r.warnings?.map((w) => (
                <p key={w} className="text-2xs text-pretty text-warning">
                  {w}
                </p>
              ))}
              <ol className="flex flex-col gap-0.5">
                {r.steps.map((s, i) => (
                  <li key={`${s.at}:${i}`} className="grid grid-cols-[118px_56px_1fr] gap-2 text-2xs leading-4">
                    <span className="tabular font-mono text-fg-subtle">{clock(s.at)}</span>
                    <span className={cn("font-mono", logTone[s.state])}>{s.step}</span>
                    <span className="text-pretty text-fg-muted">{s.message ?? s.state}</span>
                  </li>
                ))}
              </ol>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.li>
  );
}
