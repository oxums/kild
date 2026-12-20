// The shield on a service card (D203): shown when the running image has
// findings at or above the policy severity, after the project's ignores.
// One environment query feeds every card; scan.report on env.<id> refreshes it.
import { ShieldAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useSpring } from "@/lib/motion";
import { useTopic } from "@/live/LiveProvider";
import { openDeployment } from "@/panel/panel-store";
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
  const flagged = row?.flagged ?? 0;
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
          <Tip content={`${flagged} ${flagged === 1 ? "vulnerability" : "vulnerabilities"} at ${env.data?.severity} or above. Click to review.`}>
            <button
              type="button"
              aria-label={`${flagged} vulnerabilities, open the security report`}
              className="grid size-5 place-items-center rounded-xs text-danger transition-transform hover:bg-tint/[0.06] active:scale-90"
              onClick={(e) => (e.stopPropagation(), openDeployment(resourceId, row.deploymentId, "security"))}
              onPointerDown={(e) => e.stopPropagation()}
            >
              <ShieldAlert className="size-3.5" />
            </button>
          </Tip>
        </motion.span>
      )}
    </AnimatePresence>
  );
}
