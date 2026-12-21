// The external pipeline behind a deployment built by b/gl or b/fj: its name,
// its state (the classic spinner while it builds), Open pipeline, and a context
// menu with the fast actions (open, copy links, retry, cancel; cancel confirms).
// It folds open with a spring the first time a [kild:ci] line arrives; the
// status sits in a fixed-height row, so a state change never moves anything.
import { ArrowUpRight, Copy, Workflow } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useMemo } from "react";
import { actionItem } from "@/actions/registry";
import type { Deployment } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useTopic } from "@/live/LiveProvider";
import { useLogLines } from "@/live/logs";
import { copyText } from "@/panel/CopyButton";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { ciTone, latestCi, type CiTone } from "./logic";

const TONE: Record<CiTone, string> = {
  running: "bg-accent/12 text-accent",
  success: "bg-live/12 text-live",
  failed: "bg-danger/12 text-danger",
  stopped: "bg-tint/8 text-fg-muted",
};

const ACTIVE = new Set(["queued", "waiting", "building", "deploying"]);

/** Renders nothing until the deployment's builder reports a pipeline. */
export function CiCard({ d }: { d: Deployment }) {
  useTopic(`resource.${d.resourceId}.logs`); // refcounted: also live on the Diff and Security tabs
  const { lines } = useLogLines(d.resourceId);
  const run = useMemo(() => latestCi(lines, d.id), [lines, d.id]);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const subject = { resourceId: d.resourceId, deploymentId: d.id };
  const building = ACTIVE.has(d.state);
  const onMenu = useContextMenu((): MenuEntry[] =>
    run
      ? [
          { kind: "item", label: "Open pipeline", icon: ArrowUpRight, disabled: run.url ? false : "The CI server sent no link", onSelect: () => void window.open(run.url, "_blank", "noopener") },
          { kind: "item", label: "Copy pipeline URL", icon: Copy, disabled: run.url ? false : "The CI server sent no link", onSelect: () => void copyText(run.url!, "the pipeline URL") },
          { kind: "item", label: "Copy job URL", icon: Copy, disabled: run.jobUrl ? false : "This forge has no job link for the run", onSelect: () => void copyText(run.jobUrl!, "the job URL") },
          { kind: "separator" },
          actionItem("deployment.redeploy", { subject }, "Retry"),
          ...(building ? [actionItem("deployment.abort", { subject }, "Cancel…")] : []),
        ]
      : [],
  );
  const tone = ciTone(run?.status ?? "");
  return (
    <AnimatePresence initial={false}>
      {run && (
        <motion.div key="ci" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
          <div onContextMenu={onMenu} className="my-1 flex h-10 items-center gap-2.5 rounded-md bg-surface-2 px-3 text-xs">
            <Workflow aria-hidden size={14} className="shrink-0 text-fg-subtle" />
            <span className="min-w-0 flex-1 truncate text-fg-muted select-text" title={run.label}>
              {run.label}
            </span>
            <AnimatePresence mode="popLayout" initial={false}>
              <motion.span
                key={run.status}
                initial={{ opacity: 0, y: reduce ? 0 : 6, filter: "blur(2px)" }}
                animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
                exit={{ opacity: 0, y: reduce ? 0 : -6, filter: "blur(2px)" }}
                transition={spring}
                className={cn("inline-flex h-5 shrink-0 items-center gap-1.5 rounded-full px-2 font-medium", TONE[tone])}
                aria-live="polite"
              >
                {tone === "running" && building && <SpinnerClassic size={11} />}
                {run.status.replaceAll("_", " ")}
              </motion.span>
            </AnimatePresence>
            {run.url && (
              <Button size="xs" variant="ghost" iconRight={ArrowUpRight} onClick={() => void window.open(run.url, "_blank", "noopener")}>
                Open pipeline
              </Button>
            )}
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}
