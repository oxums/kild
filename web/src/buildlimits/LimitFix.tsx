// A build that ran out of the memory it may have: one button gives it twice as
// much (up to the server's bound and the machine) and deploys again. The limit
// changes where it is set now, or for this project when it is the server's, so
// one project's need never changes everybody's builds.
import { Gauge, SlidersHorizontal } from "lucide-react";
import { useState } from "react";
import { useNavigate } from "@tanstack/react-router";
import { formatHuman } from "@/settings/number-format";
import { formatScope } from "@/settings/links";
import { writeSetting } from "@/settings/screen-write";
import { resolvedSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { SpinnerFill } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { useBuildLimits } from "./api";
import { LIMIT_MEMORY, nextMemory, raisedSince, type outOfMemory } from "./logic";

export function LimitFix({ found, projectId, environmentId, onRedeploy }: { found: NonNullable<ReturnType<typeof outOfMemory>>; projectId: string; environmentId: string; onRedeploy: () => unknown }) {
  const q = useBuildLimits({ projectId, environmentId });
  const navigate = useNavigate();
  const [busy, setBusy] = useState(false);
  const at = found.at ?? { scope: "project" as const, id: projectId };
  const l = q.data?.memory;
  const raised = !!l && raisedSince(l, found.had);
  const next = l && nextMemory(l);
  const where = at.scope === "project" ? "this project" : `this ${at.scope}`;
  const label = !l
    ? q.isError
      ? "Couldn't read the limit. Try again"
      : "Raise the limit and redeploy"
    : raised
      ? `Redeploy with ${l.value ? formatHuman(l.value, "B") : "no limit"}`
      : next
        ? `Raise to ${formatHuman(next, "B")} for ${where} and redeploy`
        : l.most && l.value >= l.most
          ? "This server gives a build no more"
          : "This machine has no more";
  const fix = async () => {
    setBusy(true);
    try {
      if (!l) {
        await q.refetch();
        return;
      }
      if (!raised && next) {
        if (!(await writeSetting(LIMIT_MEMORY, next, resolvedSetting(LIMIT_MEMORY), at))) return;
        toast({ tone: "success", title: `Builds of ${where} may use ${formatHuman(next, "B")}` });
      }
      await onRedeploy();
      await q.refetch();
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="col-span-2 flex min-h-7 flex-wrap items-center gap-2">
      <Button size="xs" variant="primary" className="min-w-72" icon={busy ? undefined : Gauge} disabled={!(raised || next || q.isError) || busy} aria-busy={busy || undefined} onClick={() => void fix()}>
        {busy && <SpinnerFill size={12} />}
        {label}
      </Button>
      <Button size="xs" variant="ghost" icon={SlidersHorizontal} onClick={() => void navigate({ to: "/settings", search: { scope: formatScope(at) }, hash: LIMIT_MEMORY })}>
        Build limits
      </Button>
    </div>
  );
}
