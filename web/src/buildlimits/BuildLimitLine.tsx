// The last line of a service's Build settings: what its builds may use, and the
// way to change that for the project. For a builder on somebody else's machines
// it says that no limit from here counts, instead of a value without effect.
import { Link } from "@tanstack/react-router";
import { Gauge } from "lucide-react";
import { SwapLabel } from "@/ui/swap-label";
import { useBuildLimits } from "./api";
import { elsewhere, LIMIT_MEMORY, summary } from "./logic";

export function BuildLimitLine({ builder, projectId, environmentId }: { builder: unknown; projectId?: string; environmentId: string }) {
  const forge = elsewhere(builder);
  const l = useBuildLimits({ projectId, environmentId }, !!projectId).data;
  return (
    <div className="mt-2 flex min-h-7 items-center gap-2 text-xs text-fg-subtle">
      <Gauge size={13} aria-hidden className="shrink-0" />
      <span className="min-w-0 flex-1">
        {forge ? `${forge} builds on its own machines, so Kild sets no limit` : l ? (summary(l) ? `One build gets at most ${summary(l)}` : "One build may use all of this machine") : "One build's limits"}
      </span>
      {projectId && !forge && (
        <Link to="/settings" search={{ scope: `project:${projectId}` }} hash={LIMIT_MEMORY} className="k-ring shrink-0 rounded-xs text-fg-muted transition-colors duration-150 hover:text-fg">
          <SwapLabel active={l && summary(l) ? "change" : "set"} items={{ set: "Set a limit", change: "Change" }} />
        </Link>
      )}
    </div>
  );
}
