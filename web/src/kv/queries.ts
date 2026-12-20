// Key-value queries and the live feed. The card and the panel share one cache
// entry per store (view, key pages, values); kv.stats events on the
// environment's topic (every kv.metrics.interval, when the version moved)
// write the new totals into the view, so the card never polls.
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";
import { kvApi, kvKey } from "./api";
import { nextCursor, patchKey, withoutKeys } from "./logic";
import type { KVKey, KVKeyPage, KVStatsEvent, KVView } from "./types";

/** The store is staged but not deployed: the server has no such store yet (or the key is gone). */
export const notFound = (e: unknown) => e instanceof ApiError && e.status === 404;

/** One store's view; `poll` re-reads it every ui.kv.refresh (the panel: namespaces change without events). */
export function useKV(id: string, poll = false) {
  const refresh = useSetting("ui.kv.refresh");
  return useQuery({
    queryKey: kvKey.view(id),
    queryFn: () => kvApi.view(id),
    staleTime: 5_000,
    refetchInterval: poll && refresh > 0 ? refresh : false,
    // 404: not deployed yet, asking again won't change that until a deploy (which refetches the environment, and this with it).
    retry: (n: number, e: unknown) => !notFound(e) && n < 2,
  });
}

export function useKeys(id: string, ns: string, prefix: string, enabled = true) {
  const limit = useSetting("ui.kv.page_size");
  return useInfiniteQuery({
    queryKey: kvKey.keys(id, ns, prefix),
    queryFn: ({ pageParam }) => kvApi.keys(id, { ns, prefix, cursor: pageParam || undefined, limit }),
    initialPageParam: "",
    getNextPageParam: (last: KVKeyPage, all: KVKeyPage[]) => nextCursor(last, all),
    staleTime: 2_000,
    enabled,
  });
}

export function useValue(id: string, ns: string, key: string | null) {
  return useQuery({
    queryKey: kvKey.value(id, ns, key ?? ""),
    queryFn: () => kvApi.value(id, ns, key!),
    enabled: key !== null,
    staleTime: 0,
    retry: (n: number, e: unknown) => !notFound(e) && n < 1,
  });
}

/** Read without subscribing (menus and actions run outside React). */
export const kvOf = (id: string) => queryClient.getQueryData<KVView>(kvKey.view(id));

/** After a change: the view (counts, namespaces), an open editor's value and every key list of the store. */
export function refreshKV(id: string) {
  void queryClient.invalidateQueries({ queryKey: kvKey.view(id) });
  void queryClient.invalidateQueries({ queryKey: kvKey.valueOf(id) });
  return queryClient.invalidateQueries({ queryKey: kvKey.keysOf(id) });
}

type Pages = { pages: KVKeyPage[]; pageParams: unknown[] };

/** Drops deleted keys from every cached list of the store at once (the refetch confirms). */
export function dropKeys(id: string, keys: readonly string[]) {
  const set = new Set(keys);
  queryClient.setQueriesData<Pages>({ queryKey: kvKey.keysOf(id) }, (d) => (d ? { ...d, pages: withoutKeys(d.pages, set) } : d));
}

/** Updates one key's row in every cached list (after a save or Set expiry). */
export function patchRow(id: string, key: string, patch: Partial<KVKey>) {
  queryClient.setQueriesData<Pages>({ queryKey: kvKey.keysOf(id) }, (d) => (d ? { ...d, pages: patchKey(d.pages, key, patch) } : d));
}

/** Writes live totals into the cached view. */
export function applyStats(qc: typeof queryClient, id: string, s: KVStatsEvent) {
  qc.setQueryData<KVView>(kvKey.view(id), (v) => (v && s.version >= v.stats.version ? { ...v, stats: s } : v));
}

const statsOf = (ev: Event): KVStatsEvent | undefined => (ev.kind === "kv.stats" && ev.payload.case === "json" ? parseJsonBytes<KVStatsEvent>(ev.payload.value) : undefined);

/** Follows kv.stats for one store on env.<envId>. */
export function useKVLive(envId: string, id: string) {
  const qc = useQueryClient();
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    if (ev.id !== id) return;
    const s = statsOf(ev);
    if (s && typeof s.keys === "number") applyStats(qc, id, s);
  });
}
