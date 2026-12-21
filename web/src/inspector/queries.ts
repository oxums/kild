// Inspector queries and the live feed. A list's key carries its filter, so a
// live capture.recorded row is written into every open list it matches (new
// rows spring in at the top without a refetch); capture.dropped updates the
// dropped count; capture_url.changed refreshes the addresses and the forward
// states of an open recording.
import { useInfiniteQuery, useQuery, useQueryClient, type InfiniteData, type QueryClient } from "@tanstack/react-query";
import { useSyncExternalStore } from "react";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { getSetting, useSetting } from "@/settings/store";
import { inspectorApi, inspectorKey } from "./api";
import { matches, prepend } from "./logic";
import type { CaptureList, CapturePage, CaptureQuery, CaptureSummary } from "./types";

type Filter = Omit<CaptureQuery, "before" | "limit">;
const filterKey = (f: Filter) => JSON.stringify({ method: f.method ?? "", status: f.status ?? "", q: f.q ?? "" });

/** A service's recordings, newest first, a page at a time; the first page also carries the rules and permissions. */
export function useServiceCaptures(serviceId: string, f: Filter) {
  const limit = useSetting("ui.inspector.page_size");
  return useInfiniteQuery({
    queryKey: inspectorKey.list(serviceId, filterKey(f)),
    queryFn: ({ pageParam }) => inspectorApi.list(serviceId, { ...f, before: pageParam || undefined, limit }),
    initialPageParam: "",
    getNextPageParam: (last: CapturePage) => last.next || undefined,
    staleTime: 10_000,
  });
}

/** A capture URL's recordings. */
export function useURLCaptures(envId: string, urlId: string, f: Filter) {
  const limit = useSetting("ui.inspector.page_size");
  return useInfiniteQuery({
    queryKey: inspectorKey.urlList(urlId, filterKey(f)),
    queryFn: ({ pageParam }) => inspectorApi.urlCaptures(envId, urlId, { ...f, before: pageParam || undefined, limit }),
    initialPageParam: "",
    getNextPageParam: (last: CapturePage) => last.next || undefined,
    staleTime: 10_000,
    enabled: !!urlId,
  });
}

export function useCapture(envId: string, id: string | null, reveal: boolean) {
  return useQuery({
    queryKey: inspectorKey.detail(id ?? "", reveal),
    queryFn: () => inspectorApi.get(envId, id!, reveal),
    enabled: !!id,
    staleTime: 60_000,
  });
}

export function useCaptureURLs(envId: string) {
  return useQuery({ queryKey: inspectorKey.urls(envId), queryFn: () => inspectorApi.urls(envId), staleTime: 30_000, enabled: !!envId });
}

/** The first page's extras (rules, permissions) without the rows. */
export const listInfo = (d: InfiniteData<CapturePage> | undefined) => d?.pages[0] as CaptureList | undefined;

// ---- just arrived: highlighted for ui.inspector.new_highlight ----

let fresh: ReadonlySet<string> = new Set();
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());
function markFresh(id: string) {
  const ms = getSetting("ui.inspector.new_highlight");
  if (!ms) return;
  fresh = new Set(fresh).add(id);
  emit();
  setTimeout(() => {
    const n = new Set(fresh);
    n.delete(id);
    fresh = n;
    emit();
  }, ms);
}
/** Whether this row arrived live a moment ago. */
export function useFresh(id: string) {
  return useSyncExternalStore(subscribe, () => fresh.has(id));
}
function subscribe(f: () => void) {
  listeners.add(f);
  return () => {
    listeners.delete(f);
  };
}

// ---- the live feed ----

const json = <T,>(ev: Event) => (ev.payload.case === "json" ? parseJsonBytes<T>(ev.payload.value) : undefined);

/** Writes a recorded row into every open list of its owner (a service or a capture URL) whose filter it matches. */
export function applyRecorded(qc: QueryClient, owner: string, s: CaptureSummary) {
  for (const prefix of [inspectorKey.service(owner), inspectorKey.url(owner)]) {
    for (const [key] of qc.getQueriesData<InfiniteData<CapturePage>>({ queryKey: prefix })) {
      const f = JSON.parse(String(key[3] ?? "{}")) as Filter;
      if (!matches(s, f)) continue;
      qc.setQueryData<InfiniteData<CapturePage>>(key, (d) => (d ? { ...d, pages: prepend(d.pages, s) } : d));
    }
  }
}

/** Follows the inspector's events on env.<envId>. */
export function useInspectorLive(envId: string) {
  const qc = useQueryClient();
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    switch (ev.kind) {
      case "capture.recorded": {
        const s = json<CaptureSummary>(ev);
        if (!s) return;
        applyRecorded(qc, ev.id, s);
        markFresh(s.id);
        return;
      }
      case "capture.dropped": {
        const d = json<{ dropped: number }>(ev);
        if (!d) return;
        for (const [key] of qc.getQueriesData<InfiniteData<CapturePage>>({ queryKey: inspectorKey.service(ev.id) }))
          qc.setQueryData<InfiniteData<CapturePage>>(key, (x) => (x?.pages[0] ? { ...x, pages: [{ ...x.pages[0], dropped: d.dropped }, ...x.pages.slice(1)] } : x));
        return;
      }
      case "capture_url.changed": {
        const d = json<{ request?: string }>(ev);
        if (d?.request) void qc.invalidateQueries({ queryKey: ["inspector", "detail", d.request] });
        else void qc.invalidateQueries({ queryKey: inspectorKey.urls(envId) });
      }
    }
  });
}
