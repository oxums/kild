// The floating pill at the bottom centre of the canvas: Add, zoom out, the
// live zoom level (click for 100 %), zoom in, fit — and, only while there are staged changes, `N changes · Review ·
// Deploy`, which springs in while the pill's width grows smoothly.
import { useQuery } from "@tanstack/react-query";
import { Maximize, Minus, Plus, Rocket } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { runAction } from "@/actions/registry";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { useSpring } from "@/lib/motion";
import { DraftPresence } from "@/screens/DraftPresence";
import { Button, IconButton } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { ActivityButton } from "./Activity";
import { deploy } from "./ops";

const Divider = () => <span aria-hidden className="mx-1 h-4 w-px shrink-0 bg-line-strong" />;

export function CanvasBar({ envId, onAdd, onReview, zoom }: { envId: string; onAdd(): void; onReview(): void; zoom?: ReactNode }) {
  const count = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.changeset?.changes.length ?? 0 }).data ?? 0;
  const spring = useSpring("bouncy");

  return (
    <div className="pointer-events-none absolute inset-x-0 bottom-4 z-10 flex justify-center">
      <div
        role="toolbar"
        aria-label="Canvas"
        className="pointer-events-auto flex h-10 items-center rounded-full bg-overlay p-1 shadow-float backdrop-blur-xl"
      >
        <Tip content="Add a service" shortcut={["a"]}>
          <Button size="sm" variant="ghost" icon={Plus} className="rounded-full pr-3 text-fg" onClick={onAdd}>
            Add
          </Button>
        </Tip>
        <Divider />
        <IconButton label="Zoom out" shortcut={["mod", "-"]} icon={Minus} size="icon-sm" className="rounded-full" onClick={() => void runAction("canvas.zoomOut")} />
        {zoom}
        <IconButton label="Zoom in" shortcut={["mod", "="]} icon={Plus} size="icon-sm" className="rounded-full" onClick={() => void runAction("canvas.zoomIn")} />
        <IconButton label="Fit everything" shortcut={["shift", "1"]} icon={Maximize} size="icon-sm" className="rounded-full" onClick={() => void runAction("canvas.fit")} />
        <ActivityButton envId={envId} />
        <DraftPresence envId={envId} />
        <AnimatePresence initial={false}>
          {count > 0 && (
            <motion.div
              key="staged"
              className="flex items-center overflow-hidden"
              initial={{ width: 0, opacity: 0 }}
              animate={{ width: "auto", opacity: 1 }}
              exit={{ width: 0, opacity: 0, transition: { ...spring, bounce: 0 } }}
              transition={spring}
            >
              <div className="flex items-center whitespace-nowrap">
                <Divider />
                <span className="flex items-center gap-1.5 px-2 text-[13px] text-fg-muted">
                  <span aria-hidden className="size-1.5 rounded-full bg-staged" />
                  <span className="tabular">{count}</span> {count === 1 ? "change" : "changes"}
                </span>
                <Tip content="See what will change">
                  <Button size="sm" variant="ghost" className="rounded-full" onClick={onReview}>
                    Review
                  </Button>
                </Tip>
                <Tip content="Apply the staged changes and deploy what changed">
                  <Button size="sm" variant="primary" icon={Rocket} className="ml-0.5 rounded-full" onClick={() => deploy(envId)}>
                    Deploy
                  </Button>
                </Tip>
              </div>
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </div>
  );
}
