// The shield on a service card (D203): shown when the running image has
// findings at or above the policy severity, after the project's ignores.
// Right-click opens the findings or hides the icon (canvas/card-icons.ts).
// One environment query feeds every card; scan.report on env.<id> refreshes it.
import { ShieldAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { hideEntries, useCardIcon } from "@/canvas/card-icons";
import { useSpring } from "@/lib/motion";
import { useTopic } from "@/live/LiveProvider";
import { openDeployment } from "@/panel/panel-store";
import { openContextMenu } from "@/ui/context-menu";
import { Tip } from "@/ui/tooltip";
import { scanApi, scanKey } from "./api";

export function ScanShield({ envId, resourceId }: { envId: string; resourceId: string }) {
  const qc = useQueryClient();
  const spring = useSpring("bouncy");
  // cancelRefetch false: every card hears the event, only one request goes out.
  useTopic(`env.${envId}`, (ev) => {
    if (ev.kind === "scan.report") void qc.invalidateQueries({ queryKey: scanKey.env(envId) }, { cancelRefetch: false });
  });
  const env = useQuery({ queryKey: scanKey.env(envId), queryFn: () => scanApi.environment(envId), retry: false, enabled: !!envId });
  const row = env.data?.enabled ? env.data.services?.find((s) => s.resourceId === resourceId) : undefined;
  const visible = useCardIcon("security", resourceId);
  const flagged = visible ? (row?.flagged ?? 0) : 0;
  const what = `${flagged} ${flagged === 1 ? "vulnerability" : "vulnerabilities"}`;
  const open = () => row && openDeployment(resourceId, row.deploymentId, "security");
  return (
    <AnimatePresence>
      {row && flagged > 0 && (
        <motion.span
          key="shield"
          className="inline-flex shrink-0"
          initial={{ scale: 0.4, opacity: 0 }}
          animate={{ scale: 1, opacity: 1 }}
          exit={{ scale: 0.4, opacity: 0, transition: { duration: 0.12 } }}
          transition={spring}
        >
          <Tip content={`${what} at ${env.data?.severity} or above. Click to review, right-click for actions.`}>
            <button
              type="button"
              aria-label={`${what}, open the security report`}
              className="grid size-5 place-items-center rounded-xs text-danger transition-transform hover:bg-tint/[0.06] active:scale-90"
              onClick={(e) => (e.stopPropagation(), open())}
              onPointerDown={(e) => e.stopPropagation()}
              onContextMenu={(e) => (e.stopPropagation(), openContextMenu(e, () => [{ kind: "label", label: what }, { kind: "item", label: "Open findings", icon: ShieldAlert, onSelect: open }, ...hideEntries("security", resourceId)]))}
            >
              <ShieldAlert className="size-3.5" />
            </button>
          </Tip>
        </motion.span>
      )}
    </AnimatePresence>
  );
}
