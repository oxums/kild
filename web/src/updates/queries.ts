// Query keys and hooks for the Updates screen.
import { useQuery, type QueryClient } from "@tanstack/react-query";
import { useSetting } from "@/settings/store";
import { updates } from "./api";
import { inFlight } from "./logic";
import type { UpdateState } from "./types";

export const uk = {
  all: ["updates"] as const,
  list: (projectId: string) => ["updates", "list", projectId] as const,
  one: (resourceId: string) => ["updates", "one", resourceId] as const,
};

/** A project's followed services: every ui.updates.refresh_interval, faster while one rolls out. */
export function useUpdates(projectId: string) {
  const fast = useSetting("ui.updates.poll_interval");
  const slow = useSetting("ui.updates.refresh_interval");
  return useQuery({
    queryKey: uk.list(projectId),
    queryFn: () => updates.list(projectId),
    enabled: !!projectId,
    refetchInterval: (q) => (q.state.data?.some(inFlight) ? fast : slow),
  });
}

/** Puts a fresh state into the project list and the single query. */
export function putUpdate(qc: QueryClient, u: UpdateState) {
  qc.setQueryData<UpdateState[]>(uk.list(u.projectId), (old) => old?.map((x) => (x.resourceId === u.resourceId ? u : x)));
  qc.setQueryData(uk.one(u.resourceId), u);
}
