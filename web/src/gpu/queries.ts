// Query cache of GPUs. The list stands under the nodes' key, so node.changed
// makes it old too; how busy they are comes with no event, so an open page reads
// it again every cluster.heartbeat.interval, like the nodes' own bars.
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useEffect } from "react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { ensureAllDefs, useResolvedSetting } from "@/settings/store";
import { gpusApi, type GpuMachine, type GpuValue } from "./api";
import { gpuCount } from "./logic";

export const gk = {
  list: ["nodes", "gpus"] as const,
  listOf: (history: boolean) => ["nodes", "gpus", history] as const,
  options: ["gpu-options"] as const,
};

/** All machines with their GPUs; history: with the last hour of each. Empty for who may not use any. */
export function useGpus(enabled: boolean, history = false) {
  const beat = useResolvedSetting("cluster.heartbeat.interval")?.value;
  useEffect(() => {
    if (enabled) void ensureAllDefs();
  }, [enabled]);
  return useQuery({
    queryKey: gk.listOf(history),
    queryFn: () => gpusApi.list(history),
    enabled,
    retry: false,
    refetchInterval: typeof beat === "number" && beat >= 1000 ? beat : false,
    placeholderData: () => (history ? queryClient.getQueryData<GpuMachine[]>(gk.listOf(false)) : undefined),
  });
}

/** What a service can choose, and what its choice would do. The last answer stays while the next one comes, so nothing blinks. */
export const useGpuOptions = (project: string | undefined, ask: { environment?: string; service?: string; replicas?: number } & GpuValue) =>
  useQuery({ queryKey: [...gk.options, project, ask], queryFn: () => gpusApi.options(project!, ask), enabled: !!project, retry: false, staleTime: 5_000, placeholderData: keepPreviousData });

/** Reads everything about GPUs again. */
export const readGpus = () => Promise.all([queryClient.invalidateQueries({ queryKey: gk.list }), queryClient.invalidateQueries({ queryKey: gk.options })]);

const anyGpu = (v: EnvironmentView) => v.resources.some((r) => gpuCount(r.config) > 0);
/** A service of the environment asks for a GPU: then it can wait for one, also with a single machine. */
export const useEnvHasGpu = (envId: string | undefined) => useQuery({ ...envQuery(envId ?? ""), enabled: !!envId, select: anyGpu }).data === true;
