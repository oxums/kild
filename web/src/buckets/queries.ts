// Query keys and hooks. The canvas and the panel share ONE list request per
// environment (every bucket node selects its own slice), so a canvas with ten
// buckets makes one call, not ten.
import { useQuery } from "@tanstack/react-query";
import type { ID } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { buckets } from "./api";
import { useBucketSetting } from "./config";
import type { Bucket } from "./types";

export const qkb = {
  list: (envId: ID) => ["buckets", envId] as const,
  keys: (envId: ID, id: ID) => ["bucket-keys", envId, id] as const,
  snapshots: (envId: ID, volumeId: ID) => ["snapshots", envId, volumeId] as const,
  snapshotCap: (envId: ID, volumeId: ID) => ["snapshot-capability", envId, volumeId] as const,
};

const listQuery = (envId: ID, refresh: number) => ({
  queryKey: qkb.list(envId),
  queryFn: () => buckets.list(envId),
  staleTime: 5_000,
  refetchInterval: refresh > 0 ? refresh : (false as const),
});

export function useBuckets(envId: ID) {
  return useQuery(listQuery(envId, useBucketSetting("ui.buckets.usage_refresh")));
}

/** One bucket's record (usage, S3 name, keys count…), from the shared list. */
export function useBucket(envId: ID, id: ID) {
  return useQuery({ ...listQuery(envId, useBucketSetting("ui.buckets.usage_refresh")), select: (l: Bucket[]) => l.find((b) => b.id === id) });
}

/** Read without subscribing (actions and menus run outside React). */
export const bucketOf = (envId: ID, id: ID) => queryClient.getQueryData<Bucket[]>(qkb.list(envId))?.find((b) => b.id === id);

export const refreshBuckets = (envId: ID) => queryClient.invalidateQueries({ queryKey: qkb.list(envId) });

// The object browser keeps its listing in its tree (files/Tree.tsx), not the
// query cache; operations tell it what changed so it re-lists only those folders.
const objectListeners = new Map<string, Set<(keys?: string[]) => void>>();

/** Called with the keys that changed (undefined: anything may have). */
export function onObjectsChanged(envId: ID, id: ID, f: (keys?: string[]) => void): () => void {
  const k = `${envId}/${id}`;
  const set = objectListeners.get(k) ?? new Set();
  objectListeners.set(k, set.add(f));
  return () => void set.delete(f);
}

/** Re-lists the folders holding `keys` in an open object browser; without keys, every folder it has loaded. */
export const refreshObjects = (envId: ID, id: ID, keys?: string[]) => objectListeners.get(`${envId}/${id}`)?.forEach((f) => f(keys));

export function useKeys(envId: ID, id: ID) {
  return useQuery({ queryKey: qkb.keys(envId, id), queryFn: () => buckets.keys(envId, id) });
}

export function useSnapshots(envId: ID, volumeId: ID, enabled = true) {
  return useQuery({ queryKey: qkb.snapshots(envId, volumeId), queryFn: () => buckets.snapshots(envId, volumeId), enabled });
}

export function useSnapshotCapability(envId: ID, volumeId: ID) {
  return useQuery({ queryKey: qkb.snapshotCap(envId, volumeId), queryFn: () => buckets.snapshotCapability(envId, volumeId), staleTime: 60_000 });
}
