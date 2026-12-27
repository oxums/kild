// How many new errors a deployment brought, at the end of its logs' tabs. It
// opens the list of them; with none there is nothing to see.
import { Bug } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { envQuery } from "@/api/queries";
import type { Deployment } from "@/api/types";
import { closeDeployment } from "@/panel/panel-store";
import { Tip } from "@/ui/tooltip";
import { full } from "./logic";
import { openErrors } from "./ops";
import { useDeploymentIssues, useIssuesLive } from "./queries";

/** Nothing of it runs yet, or ever will. */
const NEVER_RAN = new Set(["queued", "waiting", "building", "cancelled", "skipped"]);

/** A failed one may have started and died of an error. */
export function useNewErrors(d: Deployment, runs: boolean) {
  const projectId = useQuery({ ...envQuery(d.environmentId), select: (v) => v.environment.projectId }).data;
  const ask = runs && !NEVER_RAN.has(d.state);
  const q = useDeploymentIssues(projectId, d, ask);
  useIssuesLive(ask ? projectId : undefined);
  return { projectId, open: q.data?.items.filter((i) => i.status === "open").length ?? 0 };
}

/** Over the tabs' free space, so it moves none of them. */
export function NewBadge({ d, projectId, open }: { d: Deployment; projectId?: string; open: number }) {
  if (!open || !projectId) return null;
  const said = `${full(open)} new ${open === 1 ? "error" : "errors"}`;
  return (
    <Tip content={`${said} in this deployment. Click to see ${open === 1 ? "it" : "them"}.`}>
      <button
        type="button"
        aria-label={`Show ${said}`}
        onClick={() => {
          closeDeployment();
          openErrors(projectId, { deployment: d.id });
        }}
        className="k-ring k-rise tabular absolute top-1.5 right-0 inline-flex h-5 items-center gap-1 rounded-full bg-crashed/15 px-1.5 text-2xs font-medium text-crashed transition-[background-color,scale] duration-150 hover:bg-crashed/25 active:scale-[0.96]"
      >
        <Bug size={12} aria-hidden /> {full(open)}
      </button>
    </Tip>
  );
}
