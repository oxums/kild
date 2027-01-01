// An environment's releases, kept current from rollout.updated on env.<id>
// (the event carries the rollout, so no refetch per step).
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { envRolloutsKey, releaseApi, running, type Rollout } from "./api";

export const useRolloutsQuery = (envId: string | undefined) => useQuery({ queryKey: envRolloutsKey(envId ?? ""), queryFn: () => releaseApi.envRollouts(envId!), enabled: !!envId });
export const useRollouts = (envId: string | undefined) => useRolloutsQuery(envId).data ?? [];

/** The release of one deployment, if it has one. */
export const useRollout = (envId: string | undefined, depId: string | undefined) => useRollouts(envId).find((r) => r.id === depId);

/** The newest release of a service (from the cache: menus read it synchronously). */
export function rolloutOf(envId: string, resourceId: string): Rollout | undefined {
  const list = queryClient.getQueryData<Rollout[]>(envRolloutsKey(envId)) ?? [];
  return list.filter((r) => r.resourceId === resourceId).sort((a, b) => b.startedAt.localeCompare(a.startedAt))[0];
}

/** Puts a rollout from an event or an action answer in place. An ended one refetches: the list drops it once its loser is gone. */
export function putRollout(r: Rollout) {
  const key = envRolloutsKey(r.environmentId);
  if (!running(r)) void queryClient.invalidateQueries({ queryKey: key });
  queryClient.setQueryData<Rollout[]>(key, (list = []) => {
    const at = list.findIndex((x) => x.id === r.id);
    // A late event must not undo a newer state (generation is the CAS counter).
    if (at >= 0 && list[at]!.generation > r.generation) return list;
    return at >= 0 ? list.map((x, i) => (i === at ? { ...x, ...r } : x)) : [...list, r];
  });
}

export function useRolloutsLive(envId: string | undefined) {
  useRollouts(envId);
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    // Events missed while disconnected: read the list again.
    if (envId && status === "open" && was.current !== "open" && was.current !== "connecting") void queryClient.invalidateQueries({ queryKey: envRolloutsKey(envId) });
    was.current = status;
  }, [status, envId]);
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    if (ev.kind === "rollout.updated" && ev.payload.case === "json") putRollout(parseJsonBytes<Rollout>(ev.payload.value));
  });
}
