// The GPUs a service has now, above its charts in Metrics: which ones, on which
// machine, how busy and how warm. Nothing for a service without any.
import { useResource } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { useIsAdmin } from "@/nodes/queries";
import { usePlacementOn } from "@/nodes/placement-queries";
import { Skeleton } from "@/ui/skeleton";
import { gpuCount } from "./logic";
import { GpuRow } from "./parts";
import { useGpus } from "./queries";

export function ServiceGpus({ resourceId }: { resourceId: string }) {
  const { envId } = useAppContext();
  const n = gpuCount(useResource(envId ?? "", resourceId)?.config);
  const q = useGpus(n > 0, true);
  const admin = useIsAdmin() === true;
  const several = usePlacementOn();
  if (!n) return null;
  if (q.isPending) return <Skeleton className="h-[52px] rounded-lg" />;
  const mine = (q.data ?? []).flatMap((m) => m.gpus.filter((g) => g.use?.resourceId === resourceId).map((g) => ({ m, g })));
  if (!mine.length) return null;
  return (
    <ul aria-label="GPUs" className="flex flex-col rounded-lg bg-surface-2/60 p-1 shadow-[inset_0_0_0_1px_var(--color-line)]">
      {mine.map(({ m, g }) => (
        <GpuRow key={g.id} m={m} g={g} admin={admin} where={several} own />
      ))}
    </ul>
  );
}
