// Query keys, hooks and cache reducers for backups. Live events (live.ts) and
// optimistic writes go through the same reducers, so a backup started here and
// the event announcing it land as one row.
import { useInfiniteQuery, useQuery, type InfiniteData, type QueryClient } from "@tanstack/react-query";
import { useLiveStatus } from "@/live/LiveProvider";
import { getSetting, useSetting } from "@/settings/store";
import { backups } from "./api";
import { inFlight, restoreActive } from "./logic";
import type { Backup, BackupPage, InstanceExport, Restore } from "./types";

export const bk = {
  all: ["backups"] as const,
  destinations: ["backups", "destinations"] as const,
  policy: (envId: string, rid: string) => ["backups", "policy", envId, rid] as const,
  policies: (envId: string) => ["backups", "policies", envId] as const,
  /** Timeline of one resource (rid) or a whole environment (rid ""). */
  list: (envId: string, rid: string) => ["backups", "list", envId, rid] as const,
  failures: ["backups", "failures"] as const,
  restores: (envId: string) => ["backups", "restores", envId] as const,
  exports: ["backups", "exports"] as const,
  store: ["backups", "store"] as const,
};

/** Re-fetch every ui.backups.poll_interval while the socket is down and `running(data)`; live events do it otherwise. */
function usePoll<T>(running: (data: T | undefined) => boolean) {
  const offline = useLiveStatus() !== "open";
  const every = useSetting("ui.backups.poll_interval");
  return (q: { state: { data: T | undefined } }) => (offline && running(q.state.data) ? every : false);
}

type Pages = InfiniteData<BackupPage, string | undefined>;

export function useTimeline(envId: string, rid: string) {
  const size = useSetting("ui.backups.page_size");
  const poll = usePoll<Pages>((d) => !!d?.pages[0]?.items.some(inFlight));
  return useInfiniteQuery({
    queryKey: bk.list(envId, rid),
    queryFn: ({ pageParam }) => backups.backups({ environmentId: envId, resourceId: rid || undefined, after: pageParam, limit: size }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next ?? undefined,
    enabled: !!envId,
    refetchInterval: poll,
  });
}

export function usePolicy(envId: string, rid: string) {
  return useQuery({ queryKey: bk.policy(envId, rid), queryFn: () => backups.policy(envId, rid), enabled: !!envId && !!rid });
}

export function usePolicies(envId: string) {
  return useQuery({ queryKey: bk.policies(envId), queryFn: () => backups.policies(envId), enabled: !!envId });
}

export function useDestinations() {
  return useQuery({ queryKey: bk.destinations, queryFn: () => backups.destinations(), staleTime: 30_000 });
}

export function useRestores(envId: string) {
  const poll = usePoll<Restore[]>((d) => !!d?.some(restoreActive));
  return useQuery({ queryKey: bk.restores(envId), queryFn: () => backups.restores(envId), enabled: !!envId, refetchInterval: poll });
}

export function useExports() {
  const poll = usePoll<InstanceExport[]>((d) => !!d?.some((e) => e.state === "queued" || e.state === "running"));
  return useQuery({ queryKey: bk.exports, queryFn: () => backups.exports(), refetchInterval: poll });
}

export function useSystemStore() {
  return useQuery({ queryKey: bk.store, queryFn: () => backups.store(), staleTime: 60_000 });
}

/** Failed backups across the instance within ui.backups.failure_window, newest first. */
export function useFailures() {
  const win = useSetting("ui.backups.failure_window");
  return useQuery({
    queryKey: bk.failures,
    queryFn: async () => {
      const page = await backups.backups({ state: "failed", limit: 50 });
      const since = Date.now() - win;
      // One that retention is deleting right now did not fail.
      return page.items.filter((b) => b.error?.code !== "removing" && Date.parse(b.createdAt) >= since);
    },
  });
}

// ---------------------------------------------------------------- reducers

/** Inserts (newest first) or replaces a backup in a timeline's pages. Temp rows for the same resource make way for the real one. */
export function upsertBackup(data: Pages | undefined, b: Backup, tempId?: string): Pages | undefined {
  if (!data) return data;
  let found = false;
  const pages = data.pages.map((p) => ({
    ...p,
    items: p.items.flatMap((x) => {
      if (x.id === tempId) return [];
      if (x.id !== b.id) return [x];
      found = true;
      return [b];
    }),
  }));
  if (!found && pages[0]) pages[0] = { ...pages[0], items: [b, ...pages[0].items].sort((a, c) => Date.parse(c.createdAt) - Date.parse(a.createdAt)) };
  return { ...data, pages };
}

export function removeBackup(data: Pages | undefined, id: string): Pages | undefined {
  if (!data) return data;
  return { ...data, pages: data.pages.map((p) => ({ ...p, items: p.items.filter((x) => x.id !== id) })) };
}

/** Applies a backup to every timeline that shows it (its resource's and its environment's). */
export function putBackup(qc: QueryClient, b: Backup, tempId?: string) {
  for (const rid of [b.resourceId, ""]) qc.setQueryData<Pages>(bk.list(b.environmentId, rid), (d) => upsertBackup(d, b, tempId));
  if (b.state === "failed") void qc.invalidateQueries({ queryKey: bk.failures });
  if (b.state === "succeeded" || b.state === "failed") void qc.invalidateQueries({ queryKey: bk.policies(b.environmentId) });
}

export function dropBackup(qc: QueryClient, id: string, envId?: string) {
  qc.setQueriesData<Pages>({ queryKey: envId ? ["backups", "list", envId] : ["backups", "list"] }, (d) => removeBackup(d, id));
  qc.setQueryData<Backup[]>(bk.failures, (l) => l?.filter((x) => x.id !== id));
}

export function upsertById<T extends { id: string }>(list: T[] | undefined, item: T, prepend = true): T[] | undefined {
  if (!list) return list;
  const i = list.findIndex((x) => x.id === item.id);
  if (i < 0) return prepend ? [item, ...list] : [...list, item];
  const next = list.slice();
  next[i] = item;
  return next;
}

export const putRestore = (qc: QueryClient, r: Restore) => {
  if (r.purpose === "test" || r.purpose === "upgrade") return; // restore tests land on their backup's restoreTest, upgrades on their database (data/upgrade-ops.tsx)
  for (const env of new Set([r.targetEnvironmentId, r.sourceEnvironmentId])) qc.setQueryData<Restore[]>(bk.restores(env), (l) => upsertById(l, r));
};

export const putExport = (qc: QueryClient, e: InstanceExport) => qc.setQueryData<InstanceExport[]>(bk.exports, (l) => upsertById(l, e));

/** The backups already loaded for a resource (all pages). */
export function loadedBackups(qc: QueryClient, envId: string, rid: string): Backup[] {
  return qc.getQueryData<Pages>(bk.list(envId, rid))?.pages.flatMap((p) => p.items) ?? [];
}

export const pageSize = () => getSetting("ui.backups.page_size");
