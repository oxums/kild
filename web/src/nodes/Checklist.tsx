// The live checklist of a machine that joins. All its rows are always there, so
// ticking moves nothing (one that only builds has five, any other six); a step
// that failed opens into its fix with the exact command. Patterns: Coolify's "Validate connection" (the steps in
// order, run again in place), Portainer's Edge agent (the machine dials out,
// the page waits and shows it arriving), GitHub Actions' step list.
import { Check, CircleDashed, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { useKeepFocus } from "@/fixes/keep-focus";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import type { Blocked, Node, NodesStep } from "./api";
import { checklist } from "./logic";
import { CheckFix } from "./parts";

const fold = { initial: { height: 0, opacity: 0 }, animate: { height: "auto", opacity: 1 }, exit: { height: 0, opacity: 0 } };
const said = { waiting: "waiting", running: "in progress", done: "done", failed: "failed" };

function Mark({ state, boot }: { state: NodesStep["state"]; boot: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const hide = { opacity: 0, scale: reduce ? 1 : 0.4 };
  return (
    <span className="relative grid size-4 shrink-0 place-items-center">
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span key={state} initial={hide} animate={{ opacity: 1, scale: 1 }} exit={hide} transition={spring} className="grid place-items-center">
          {state === "done" ? (
            <span className="grid size-4 place-items-center rounded-full bg-live/15 text-live">
              <Check aria-hidden size={11} strokeWidth={3} />
            </span>
          ) : state === "failed" ? (
            <span className="grid size-4 place-items-center rounded-full bg-crashed/15 text-crashed">
              <X aria-hidden size={11} strokeWidth={3} />
            </span>
          ) : state === "running" ? (
            boot ? <SpinnerTrace size={14} className="text-building" /> : <SpinnerClassic size={14} className="text-building" />
          ) : (
            <CircleDashed aria-hidden size={14} className="text-fg-faint" />
          )}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** overHttp: the button that goes on over HTTP, shown in the step that TCP failed. role: what the machine will be for, before it joined. */
export function Checklist({ n, over, blocked, role, overHttp }: { n: Node | undefined; over?: boolean; blocked?: Blocked; role?: Node["role"]; overHttp?: ReactNode }) {
  const spring = useSpring("snappy");
  const rows = checklist(n, over, blocked, role);
  const keep = useKeepFocus(rows.find((r) => r.state === "failed")?.id ?? "", true); // the step that failed takes its buttons along
  return (
    <div {...keep} tabIndex={-1} className="outline-none">
      <ol className="flex flex-col" aria-label="Joining, step by step">
        <AnimatePresence initial={false}>
          {rows.map((r) => (
            <motion.li key={r.id} {...fold} transition={spring} className="overflow-hidden">
              <div className="flex h-7 items-center gap-2.5 text-[13px]">
                <Mark state={r.state} boot={r.id === "ready"} />
                <span className={cn("truncate transition-colors duration-[calc(240ms*var(--k-dur,1))]", r.state === "waiting" ? "text-fg-subtle" : r.state === "failed" ? "text-crashed" : "text-fg")}>{r.title}</span>
                <span className="sr-only">, {said[r.state]}</span>
              </div>
              <AnimatePresence initial={false}>
                {r.problems.length > 0 && (
                  <motion.div role="alert" {...fold} transition={spring} className="overflow-hidden">
                    <div className="ml-[26px] flex flex-col gap-2 pb-2.5">
                      {r.problems.map((p, i) => (
                        <CheckFix key={p.name || i} check={p} />
                      ))}
                      {r.http && overHttp}
                    </div>
                  </motion.div>
                )}
              </AnimatePresence>
            </motion.li>
          ))}
        </AnimatePresence>
      </ol>
    </div>
  );
}
