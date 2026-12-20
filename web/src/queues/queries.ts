// Queue queries and the live feed. The card and the panel share one cache
// entry per queue (view, metrics, message pages); queue.stats events on the
// environment's topic (every queue.metrics.interval) write the new sample
// into both, so neither polls for depth.
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { getSetting, useSetting } from "@/settings/store";
import { queueKey, queuesApi } from "./api";
import { appendSample, nextCursor } from "./logic";
import type { MessagePage, MessageState, QueueSample, QueueStatsEvent, QueueView } from "./types";

/** The queue is staged but not deployed: the server has no such queue yet. */
export const notDeployed = (e: unknown) => e instanceof ApiError && e.status === 404;

const viewQuery = (id: string, refresh: number) => ({
  queryKey: queueKey.view(id),
  queryFn: () => queuesApi.view(id),
  staleTime: 5_000,
  refetchInterval: refresh > 0 ? refresh : (false as const),
  // 404: not deployed yet, asking again won't change that until a deploy (which refetches the environment, and this with it).
  retry: (n: number, e: unknown) => !notDeployed(e) && n < 2,
});

/** One queue's view; `poll` re-reads it every ui.queues.refresh (the panel: consumers and push states change without events). */
export function useQueue(id: string, poll = false) {
  const refresh = useSetting("ui.queues.refresh");
  return useQuery(viewQuery(id, poll ? refresh : 0));
}

export function useQueueMetrics(id: string, enabled = true) {
  return useQuery({ queryKey: queueKey.metrics(id), queryFn: () => queuesApi.metrics(id), staleTime: Infinity, enabled });
}

export function useMessages(id: string, state: MessageState | "") {
  const limit = useSetting("ui.queues.page_size");
  return useInfiniteQuery({
    queryKey: queueKey.messages(id, state),
    queryFn: ({ pageParam }) => queuesApi.messages(id, { state, after: pageParam || undefined, limit }),
    initialPageParam: 0,
    getNextPageParam: (last: MessagePage, pages: MessagePage[]) => nextCursor(last, pages.at(-2)),
    staleTime: 2_000,
  });
}

/** Read without subscribing (menus and actions run outside React). */
export const queueOf = (id: string) => queryClient.getQueryData<QueueView>(queueKey.view(id));

/** After a change: the view (depth, problem) and every message list of the queue. */
export function refreshQueue(id: string) {
  void queryClient.invalidateQueries({ queryKey: queueKey.view(id) });
  return queryClient.invalidateQueries({ queryKey: queueKey.messagesOf(id) });
}

/** Writes a live sample into the cache: the view's stats and the metrics history. */
export function applyStats(qc: typeof queryClient, e: QueueStatsEvent) {
  const s = e.sample;
  qc.setQueryData<QueueView>(queueKey.view(e.queue), (v) => (v ? { ...v, stats: s, total: s.ready + s.inflight + s.dead } : v));
  qc.setQueryData<QueueSample[]>(queueKey.metrics(e.queue), (l) => (l ? appendSample(l, s, Math.max(l.length, getSetting("ui.queues.spark_points"))) : l));
}

const statsOf = (ev: Event): QueueStatsEvent | undefined => (ev.kind === "queue.stats" && ev.payload.case === "json" ? parseJsonBytes<QueueStatsEvent>(ev.payload.value) : undefined);

/** Follows queue.stats for one queue on env.<envId>. */
export function useQueueLive(envId: string, id: string) {
  const qc = useQueryClient();
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    if (ev.id !== id) return;
    const e = statsOf(ev);
    if (e?.sample) applyStats(qc, { ...e, queue: id });
  });
}
