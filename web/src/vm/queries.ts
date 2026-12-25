// Machine queries and their live feed. The card and the panel share one cache
// entry per machine; it is read again on vm.updated and when its deployment
// moves, and every ui.vm.refresh while it is on its way (booting, shutting
// down, cloud-init), which sends no events.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ApiError } from "@/api/api";
import { envQuery, useResource } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { useTopic } from "@/live/LiveProvider";
import { vmApi, vmKey, type VmView } from "./api";
import { useVmSetting } from "./config";
import { machineOf } from "./logic";
import { usePending } from "./store";

/** Whether the selected resource is a machine (CanvasPage picks the panel with it). */
export function useIsVM(envId: string, id: string | undefined): boolean {
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => !!id && v.resources.some((r) => r.id === id && r.kind === "vm") }).data ?? false;
}

/** A system that never asks for an address is not waited for longer than a hundred reads. */
const onItsWay = (v: VmView | undefined, refresh: number) =>
  !!v &&
  (v.state === "creating" ||
    v.state === "starting" ||
    v.state === "stopping" ||
    v.cloudInit?.status === "running" ||
    (v.state === "running" && !v.address && Date.now() - Date.parse(v.startedAt ?? "") < refresh * 100));

/** Reads a machine again. The list goes too, also one on its way: it may be from before what just happened. */
export function rereadVM(envId: string, id: string) {
  queryClient.removeQueries({ queryKey: vmKey.list(envId) });
  void queryClient.invalidateQueries({ queryKey: vmKey.view(id) });
}

/** One machine as it is now; not asked before its first deployment, when there is none. */
export function useVM(envId: string, id: string) {
  const deployed = !!useResource(envId, id)?.status;
  const refresh = useVmSetting("ui.vm.refresh");
  const qc = useQueryClient();
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    if (ev.id !== id || (ev.kind !== "vm.updated" && ev.kind !== "resource.status")) return;
    rereadVM(envId, id);
  });
  return useQuery({
    queryKey: vmKey.view(id),
    // The cards of an environment ask in the same moment: one request answers them all.
    queryFn: async () => {
      const list = await qc.fetchQuery({ queryKey: vmKey.list(envId), queryFn: () => vmApi.list(envId), staleTime: 500 });
      const v = list.find((x) => x.id === id);
      if (!v) throw new ApiError(404, "No such machine", "It was deleted meanwhile. Reload the page.", "not_found");
      return v;
    },
    enabled: deployed,
    staleTime: 5_000,
    refetchInterval: (q) => (refresh > 0 && onItsWay(q.state.data, refresh) ? refresh : false),
  });
}

/** The machine's state for a card or the panel: its deployment, its own view and what was just asked. */
export function useMachine(envId: string, id: string) {
  const r = useResource(envId, id);
  const q = useVM(envId, id);
  const pending = usePending(id);
  return { r, q, v: q.data, pending, m: machineOf(r?.status, q.data, pending) };
}

/** Read without subscribing (menus and actions run outside React). */
export const vmOf = (id: string) => queryClient.getQueryData<VmView>(vmKey.view(id));

/** Nothing on this server runs machines yet: the answer says what to install. */
export const isUnavailable = (e: unknown) => e instanceof ApiError && e.code === "vm_unavailable";

export function useVMImages(envId: string) {
  return useQuery({
    queryKey: vmKey.images(envId),
    queryFn: () => vmApi.images(envId),
    enabled: !!envId,
    staleTime: 10 * 60_000, // the server reads the list again at most every imageListMinutes
    retry: (n, e) => !isUnavailable(e) && n < 1,
  });
}
