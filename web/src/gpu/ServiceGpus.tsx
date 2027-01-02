// The GPUs a service has now, above its charts in Metrics: which ones, on which
// machine, how busy and how warm. Nothing for a service that asks for none.
import { RotateCw } from "lucide-react";
import { useResource } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { useIsAdmin } from "@/nodes/queries";
import { cn } from "@/lib/cn";
import { usePlacementOn } from "@/nodes/placement-queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Skeleton } from "@/ui/skeleton";
import { gpuCount } from "./logic";
import { GpuRow } from "./parts";
import { useGpus } from "./queries";

const ROW = 46; // a GpuRow
const BOX = "flex flex-col rounded-lg bg-surface-2/60 p-1 shadow-[inset_0_0_0_1px_var(--color-line)]";

export function ServiceGpus({ resourceId }: { resourceId: string }) {
  const { envId } = useAppContext();
  const config = useResource(envId ?? "", resourceId)?.config;
  const n = gpuCount(config);
  const q = useGpus(n > 0, true);
  const admin = useIsAdmin() === true;
  const several = usePlacementOn();
  if (!n) return null;
  // As high as its rows, so the charts below stay where they are.
  if (q.isPending) return <Skeleton className="rounded-lg" style={{ height: n * (Number(config?.replicas) || 1) * ROW + 8 }} />;
  const mine = (q.data ?? []).flatMap((m) => m.gpus.filter((g) => g.use?.resourceId === resourceId).map((g) => ({ m, g })));
  if (!mine.length)
    return (
      <output className={cn(BOX, "flex-row items-center gap-3 px-3.5 text-xs text-fg-subtle")} style={{ minHeight: ROW + 8 }}>
        <p className="min-w-0 flex-1 text-pretty">{q.error ? `Couldn't load its GPUs. ${errorText(q.error)}` : "It has no GPU right now."}</p>
        {q.error && (
          <Button size="xs" icon={RotateCw} onClick={() => void q.refetch()}>
            Retry
          </Button>
        )}
      </output>
    );
  return (
    <ul aria-label="GPUs" className={BOX}>
      {mine.map(({ m, g }) => (
        <GpuRow key={g.id} m={m} g={g} admin={admin} where={several} own />
      ))}
    </ul>
  );
}
