// A publisher's preflight checks and problems as a compact checklist, like
// Vercel's domain configuration panel: one row per check, its state as an
// icon, and for anything not ok what happened, why and the fix, with a copy
// button for commands. One of several lines (a role to apply) is shown whole, to be
// read before it is run. Rows spring in staggered so a long list reads top down.
import { CircleCheck, CircleMinus, CircleX, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { useSetting } from "@/settings/store";
import type { PublishCheck, PublishProblem } from "./api";


const ICON = {
  ok: { Icon: CircleCheck, tone: "text-live", label: "Passed" },
  warn: { Icon: TriangleAlert, tone: "text-warning", label: "Warning" },
  error: { Icon: CircleX, tone: "text-danger", label: "Failed" },
  skipped: { Icon: CircleMinus, tone: "text-fg-subtle", label: "Skipped" },
} as const;

type Row = Pick<PublishCheck, "what" | "why" | "fix" | "command"> & { id: string; state: PublishCheck["state"] };

const fromProblem = (p: PublishProblem, i: number): Row => ({ id: `${p.code}:${p.host ?? ""}:${i}`, state: p.severity === "error" ? "error" : "warn", what: p.host ? `${p.host}: ${p.what}` : p.what, why: p.why, fix: p.fix, command: p.command });

/** detail: the answer to a press (a component's Test connection): rows that passed say what was found too, and all spring in. */
export function CheckList({ checks, problems, label, detail }: { checks?: readonly PublishCheck[]; problems?: readonly PublishProblem[]; label: string; detail?: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const stagger = useSetting("ui.publishing.check_stagger") / 1000; // seconds between rows
  const rows: Row[] = [...(checks ?? []), ...(problems ?? []).map(fromProblem)];
  return (
    <ul aria-label={label} aria-live="polite" className="flex flex-col gap-0.5">
      <AnimatePresence initial={!!detail}>
        {rows.map((c, i) => {
          const s = ICON[c.state];
          const open = c.state !== "ok" && c.state !== "skipped";
          return (
            <motion.li
              key={c.id}
              layout="position"
              initial={{ opacity: 0, y: reduce ? 0 : -4, scale: reduce ? 1 : 0.98 }}
              animate={{ opacity: 1, y: 0, scale: 1, transition: { ...spring, delay: reduce ? 0 : i * stagger } }}
              exit={{ opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }}
              className={cn("flex items-start gap-2 rounded-sm px-2 py-1 text-xs", open && (c.state === "error" ? "bg-danger/[0.07]" : "bg-warning/[0.07]"))}
              data-check={c.id}
              data-state={c.state}
            >
              <s.Icon size={13} className={cn("mt-px shrink-0", s.tone)} aria-label={s.label} />
              <div className="min-w-0 flex-1">
                <p className={cn("text-pretty", c.state === "skipped" ? "text-fg-subtle" : "text-fg")}>{c.what}</p>
                {(open || detail) && c.why && <p className="mt-0.5 text-pretty text-fg-subtle">{c.why}</p>}
                {open && c.fix && <p className="mt-0.5 text-pretty text-fg-muted">{c.fix}</p>}
                {c.command && (
                  <div className={cn("mt-1 flex gap-1 rounded-xs bg-bg/60 py-0.5 pr-0.5 pl-2", c.command.includes("\n") ? "items-start" : "items-center")}>
                    {c.command.includes("\n") ? (
                      // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard must reach it
                      <pre tabIndex={0} aria-label="Command" className="k-ring max-h-40 min-w-0 flex-1 overflow-auto rounded-xs py-1 font-mono text-2xs leading-4 text-fg-muted">
                        {c.command}
                      </pre>
                    ) : (
                      <code className="min-w-0 flex-1 truncate font-mono text-2xs text-fg-muted select-all" title={c.command}>
                        {c.command}
                      </code>
                    )}
                    <CopyButton text={c.command} what="command" />
                  </div>
                )}
              </div>
            </motion.li>
          );
        })}
      </AnimatePresence>
    </ul>
  );
}
