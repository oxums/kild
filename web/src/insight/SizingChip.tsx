// The right-sizing chip on a service card (D214): a small gauge when the
// service has a suggestion. None for an out-of-memory kill (owner, 2026-12-30): the
// card says Crashed, and the deployment and the Metrics page how to fix it.
// Click opens its rows on the Metrics page; right-click has the top
// suggestion's actions and hides the icon. One environment query feeds every card; the slot is
// reserved by AnimatePresence only while shown, inside the title row's gap.
import { useQueryClient } from "@tanstack/react-query";
import { Gauge } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { MouseEvent } from "react";
import { router } from "@/app/router";
import { useAppContext } from "@/app/context";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { hideEntries, useCardIcon } from "@/canvas/card-icons";
import { useSpring } from "@/lib/motion";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { insightKey, useSuggestions } from "./api";
import { changeText, copyText, dimLabel, sortSuggestions, suggestionMenu } from "./logic";
import { applySuggestion, dismissSuggestion } from "./SizingSection";

export function SizingChip({ envId, resourceId }: { envId: string; resourceId: string }) {
  const qc = useQueryClient();
  const spring = useSpring("bouncy");
  const { projectId } = useAppContext();
  const q = useSuggestions(envId);
  const visible = useCardIcon("sizing", resourceId);
  const mine = visible && q.data ? sortSuggestions((q.data.suggestions ?? []).filter((s) => s.resourceId === resourceId && !s.oom)) : [];
  const top = mine[0];
  const refresh = () => void qc.invalidateQueries({ queryKey: insightKey.env(envId) });
  const open = () => projectId && void router.navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: { svc: resourceId } });
  const menu = (): MenuEntry[] => {
    if (!top || !q.data) return [];
    const list = q.data;
    return [
      { kind: "label", label: `${dimLabel(top)}: ${changeText(top).from} → ${changeText(top).to}` },
      { kind: "item", label: mine.length > 1 ? `Open all ${mine.length} suggestions` : "Open suggestion", icon: Gauge, onSelect: open },
      ...suggestionMenu(
        top,
        list.dismissDays,
        {
          apply: () => void applySuggestion(top, envId, refresh),
          dismiss: () => void dismissSuggestion(top, { days: list.dismissDays }, refresh),
          dismissForGood: () => void dismissSuggestion(top, { forGood: true }, refresh),
          why: open,
          copy: () => void navigator.clipboard.writeText(copyText(top)).then(() => toast({ title: "Copied the suggestion", tone: "success" })),
          copyId: () => void navigator.clipboard.writeText(top.id).then(() => toast({ title: "Copied the id", tone: "success" })),
        },
        true,
      ),
      mentionItem(resourceMention(envId, resourceId)),
      ...hideEntries("sizing", resourceId),
    ];
  };
  const tip = top ? `${top.summary}${mine.length > 1 ? ` (+${mine.length - 1} more)` : ""}. Click to review, right-click for actions.` : "";
  return (
    <AnimatePresence>
      {top && (
        <motion.span
          key="sizing"
          className="inline-flex shrink-0"
          initial={{ scale: 0.4, opacity: 0 }}
          animate={{ scale: 1, opacity: 1 }}
          exit={{ scale: 0.4, opacity: 0, transition: { duration: 0.12 } }}
          transition={spring}
        >
          <Tip content={tip}>
            <button
              type="button"
              aria-label={`Right-sizing: ${tip}`}
              className="grid size-5 place-items-center rounded-xs text-fg-muted transition-transform hover:bg-tint/[0.06] active:scale-90"
              onClick={(e) => (e.stopPropagation(), open())}
              onPointerDown={(e) => e.stopPropagation()}
              onContextMenu={(e: MouseEvent) => (e.stopPropagation(), openContextMenu(e, menu))}
            >
              <Gauge className="size-3.5" />
            </button>
          </Tip>
        </motion.span>
      )}
    </AnimatePresence>
  );
}
