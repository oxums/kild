// Queries for the layer screens. The server says cache.changed on the
// instance topic when a build or a clean-up changed something; then what is
// open is read again.
import { keepPreviousData, useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";
import { layersApi } from "./api";
import type { LayerCleanup, LayerListInput, LayerMap, RulesChange, Selection, StepsInput } from "./types";

export const lk = {
  all: ["layers"] as const,
  map: (project: string) => ["layers", "map", project] as const,
  layer: (cache: string, id: string) => ["layers", "layer", cache, id] as const,
  rules: (project: string) => ["layers", "rules", project] as const,
  service: (id: string) => ["layers", "service", id] as const,
};

export const useLayerMap = (project: string) => useQuery({ queryKey: lk.map(project), queryFn: () => layersApi.map(project || undefined), placeholderData: keepPreviousData, staleTime: 5000 });
/** Every BuildKit is somebody else's: Kild only looks, and its rules and pins reach nothing. */
export const useReadOnly = () => {
  const caches = useLayerMap("").data?.caches;
  return !!caches?.length && caches.every((c) => c.outside);
};
export const useLayer = (cache: string, id: string) => useQuery({ queryKey: lk.layer(cache, id), queryFn: () => layersApi.layer(cache, id), enabled: !!id, staleTime: 5000, retry: false });
export const useLayerServices = () => useQuery({ queryKey: ["layers", "services"], queryFn: () => layersApi.services(), staleTime: 5000 });
export const useSteps = (i: StepsInput) => useQuery({ queryKey: ["layers", "steps", i], queryFn: () => layersApi.steps(i), enabled: !!i.serviceId, staleTime: 5000 });
export const useRules = (project: string) => useQuery({ queryKey: lk.rules(project), queryFn: () => layersApi.rules(project || undefined), staleTime: 5000 });

export const useLayerList = (i: LayerListInput, enabled: boolean) =>
  useInfiniteQuery({
    queryKey: ["layers", "list", i],
    queryFn: ({ pageParam }) => layersApi.list({ ...i, offset: pageParam }),
    initialPageParam: 0,
    getNextPageParam: (p) => p.next || undefined,
    enabled,
    staleTime: 5000,
  });

/** v, once it has stood still for ui.cache.preview_delay. */
export function useSettled<T>(v: T): T {
  const wait = useSetting("ui.cache.preview_delay");
  const [out, setOut] = useState(v);
  const key = JSON.stringify(v);
  const last = useRef(v);
  useEffect(() => {
    last.current = v;
  });
  useEffect(() => {
    const t = setTimeout(() => setOut(last.current), wait);
    return () => clearTimeout(t);
  }, [key, wait]);
  return out;
}

/** What a clean-up would do. Never from the cache of an earlier visit: its token may be spent. */
export function useCleanupPreview(sel: Selection, enabled = true) {
  const settled = useSettled(sel);
  const q = useQuery({ queryKey: ["layers", "preview", settled], queryFn: () => layersApi.preview(settled), enabled, placeholderData: keepPreviousData, staleTime: 60_000, gcTime: 0, retry: false, meta: { asks: true } });
  return { ...q, fresh: !q.isPlaceholderData && !q.isFetching && JSON.stringify(settled) === JSON.stringify(sel) };
}

export function useRulesEffect(change: RulesChange, enabled: boolean) {
  const settled = useSettled(change);
  const q = useQuery({ queryKey: ["layers", "effect", settled], queryFn: () => layersApi.previewRules(settled), enabled, placeholderData: keepPreviousData, gcTime: 0, retry: false, meta: { asks: true } });
  return { ...q, fresh: !q.isPlaceholderData && !q.isFetching && JSON.stringify(settled) === JSON.stringify(change) };
}

/** Follows cache.changed while a layer screen is open: whether a build runs, and how far a clean-up is. */
export function useLayersLive(): { building: boolean; cleanup: LayerCleanup | null } {
  const qc = useQueryClient();
  const [s, setS] = useState<{ building: boolean; cleanup: LayerCleanup | null }>({ building: false, cleanup: null });
  useTopic("instance", (ev) => {
    if (ev.kind !== "cache.changed" || ev.payload.case !== "json") return;
    const next = parseJsonBytes<{ building?: boolean; cleanup?: LayerCleanup }>(ev.payload.value);
    if (!next) return;
    setS({ building: !!next.building, cleanup: next.cleanup ?? null });
    if (next.cleanup) qc.setQueriesData<LayerMap>({ queryKey: ["layers", "map"] }, (m) => m && { ...m, cleanup: next.cleanup });
    if (!next.cleanup?.running) void qc.invalidateQueries({ queryKey: lk.all });
  });
  return s;
}
