// "2 of 3 nodes fit now", with what speaks for each or against it. Asked again
// while it is shown. The rows are as many as there are nodes from the start, so
// an answer moves nothing.
import { Check, Clock, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { SettingText } from "@/settings/SettingLink";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Skeleton } from "@/ui/skeleton";
import { AutoHeight } from "@/ui/swap";
import type { Needs, NodeMatch, Scope } from "./api";
import { useMatch } from "./queries";

const STATES = {
  fits: { Icon: Check, word: "Fits", tone: "text-live" },
  later: { Icon: Clock, word: "Not now", tone: "text-warning" },
  never: { Icon: X, word: "Does not fit", tone: "text-fg-subtle" },
} as const;

function title(m: NodeMatch) {
  const nodes = m.of === 1 ? "node" : "nodes";
  if (!m.of) return "There is no node to choose from";
  if (m.fit) return m.fit === m.of && m.of > 1 ? `All ${m.of} nodes fit now` : `${m.fit} of ${m.of} ${nodes} ${m.fit === 1 ? "fits" : "fit"} now`;
  return m.state === "later" ? "No node fits now" : "No node can ever fit";
}

/** rows: how many nodes there are, while nothing else says it. quiet: which one is the best is not said. */
export function FitLine({ needs, scope, rows = 1, quiet }: { needs: Needs; scope: Scope; rows?: number; quiet?: boolean }) {
  const q = useMatch(needs, scope);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const most = useSetting("ui.nodes.match_reasons");
  const [all, setAll] = useState(false);
  const m = q.data;
  const wrong = q.error && q.fresh ? errText(q.error) : "";
  const shown = m?.order.slice(0, all ? undefined : most) ?? [];
  const more = (m?.order.length ?? rows) - most;
  return (
    <>
      {/* In sight while the rows above are worked on, however long they are. */}
      <div className={cn("flex min-h-8 items-center gap-2", !quiet && "sticky bottom-0 z-10 -mx-1 -mb-2 bg-[var(--needs-bg,var(--color-surface))] px-1")} aria-busy={!m && !wrong}>
          <output className={cn("min-w-0 flex-1 text-xs font-medium text-pretty tabular", wrong ? "text-danger" : m && !m.fit ? "text-warning" : "text-fg")}>
            {wrong ? <SettingText text={wrong} /> : m ? title(m) : <Skeleton className="h-3.5 w-36" />}
          </output>
          {wrong && (
            <Button size="xs" onClick={() => q.refetch()}>
              Look again
            </Button>
          )}
      </div>
      <AutoHeight>
        <div className="flex flex-col gap-1">
        {m ? (
          <ul aria-label="Nodes" className={cn("flex flex-col transition-opacity duration-[calc(160ms*var(--k-dur,1))]", (wrong || q.isPlaceholderData) && "opacity-50")}>
            <AnimatePresence initial={false} mode="popLayout">
              {shown.map((p) => {
                const s = STATES[p.state];
                return (
                  <motion.li key={p.id} layout={reduce ? false : "position"} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring} className="flex min-h-6 items-start gap-2 py-0.5 text-xs leading-5">
                    <s.Icon size={13} aria-label={s.word} className={cn("mt-1 shrink-0", s.tone)} strokeWidth={2.4} />
                    <span className="w-24 shrink-0 truncate text-fg" title={p.name}>{p.name}</span>
                    <span className="min-w-0 flex-1 text-pretty break-words text-fg-subtle">{quiet && p.state === "fits" ? "" : p.reason}</span>
                  </motion.li>
                );
              })}
            </AnimatePresence>
          </ul>
        ) : (
          !wrong && Array.from({ length: Math.min(rows, most) }, (_, i) => <Skeleton key={i} className="my-1 h-4" />)
        )}
        {more > 0 && !wrong && (
          <Button size="xs" variant="ghost" className="self-start" aria-expanded={all} disabled={!m} onClick={() => setAll(!all)}>
            {all ? "Show fewer" : `${more} more`}
          </Button>
        )}
        </div>
      </AutoHeight>
    </>
  );
}
