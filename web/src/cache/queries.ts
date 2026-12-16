// Query keys and hooks for the cache screens.
import { useQuery } from "@tanstack/react-query";
import { useSetting } from "@/settings/store";
import { cache } from "./api";
import { updateBusy } from "./logic";
import type { UpdateState } from "./types";

export const ck = {
  all: ["cache"] as const,
  usage: (projectId: string) => ["cache", "usage", projectId] as const,
  mirrors: (items: boolean) => ["cache", "mirrors", items] as const,
  hosts: ["cache", "mirrors", "hosts"] as const,
  images: ["cache", "images"] as const,
  updates: (projectId: string) => ["cache", "updates", projectId] as const,
  update: (resourceId: string) => ["cache", "update", resourceId] as const,
};

/** Usage of every project you can read (projectId ""), or one. */
export function useCacheUsage(projectId = "") {
  const every = useSetting("ui.cache.refresh_interval");
  return useQuery({ queryKey: ck.usage(projectId), queryFn: () => cache.usage(projectId || undefined), refetchInterval: every, staleTime: 10_000 });
}

/** The node's pulled images (agent image store). */
export function useNodeImages() {
  const every = useSetting("ui.cache.refresh_interval");
  return useQuery({ queryKey: ck.images, queryFn: () => cache.images(), refetchInterval: every, staleTime: 10_000 });
}

export function useMirrors(items = false) {
  const every = useSetting("ui.cache.refresh_interval");
  return useQuery({ queryKey: ck.mirrors(items), queryFn: () => cache.mirrors(items), refetchInterval: every, staleTime: 10_000 });
}

export function useMirrorHosts(enabled: boolean) {
  return useQuery({ queryKey: ck.hosts, queryFn: () => cache.mirrorHosts(), enabled, staleTime: 60_000 });
}

/** Followed services of a project; re-fetched every ui.cache.poll_interval while one rolls out. */
export function useUpdates(projectId: string) {
  const every = useSetting("ui.cache.poll_interval");
  return useQuery({
    queryKey: ck.updates(projectId),
    queryFn: () => cache.updates(projectId),
    enabled: !!projectId,
    refetchInterval: (q) => (q.state.data?.some(updateBusy) ? every : false),
  });
}

/** Puts a fresh state into both the project list and the single query. */
export function putUpdate(qc: import("@tanstack/react-query").QueryClient, u: UpdateState) {
  qc.setQueryData<UpdateState[]>(ck.updates(u.projectId), (old) => old?.map((x) => (x.resourceId === u.resourceId ? u : x)));
  qc.setQueryData(ck.update(u.resourceId), u);
}
