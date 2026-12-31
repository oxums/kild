// Query keys and hooks for the cache screens.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";
import { cache } from "./api";
import { updateBusy } from "./logic";
import type { ImagePruneProgress, ToolId, UpdateState } from "./types";

export const ck = {
  all: ["cache"] as const,
  usage: (projectId: string) => ["cache", "usage", projectId] as const,
  mirrors: (items: boolean) => ["cache", "mirrors", items] as const,
  hosts: ["cache", "mirrors", "hosts"] as const,
  images: ["cache", "images"] as const,
  updates: (projectId: string) => ["cache", "updates", projectId] as const,
  update: (resourceId: string) => ["cache", "update", resourceId] as const,
  tools: (projectId: string) => ["cache", "tools", projectId] as const,
  toolToken: (projectId: string, tool: string, readOnly: boolean) => ["cache", "tool-token", projectId, tool, readOnly] as const,
};

/** Usage of every project you can read (projectId ""), or one. */
export function useCacheUsage(projectId = "") {
  const every = useSetting("ui.cache.refresh_interval");
  return useQuery({ queryKey: ck.usage(projectId), queryFn: () => cache.usage(projectId || undefined), refetchInterval: every, staleTime: 10_000 });
}

/** A project's tool caches (Turborepo, Nx, Bazel…). */
export function useToolCaches(projectId: string) {
  const every = useSetting("ui.cache.refresh_interval");
  return useQuery({ queryKey: ck.tools(projectId), queryFn: () => cache.toolCaches(projectId), enabled: !!projectId, refetchInterval: every, staleTime: 10_000 });
}

/**
 * A token and one tool's settings for use outside Kild. Minted once per
 * (project, tool, read-only) while the sheet is open, then kept: every
 * mint is audited, so reopening the sheet shows the same token.
 */
export function useToolToken(projectId: string, tool: ToolId, readOnly: boolean, enabled: boolean) {
  return useQuery({ queryKey: ck.toolToken(projectId, tool, readOnly), queryFn: () => cache.toolToken({ projectId, tools: [tool], readOnly }), enabled: enabled && !!projectId, staleTime: Infinity, gcTime: 10 * 60_000, retry: false });
}

/** A machine's pulled images (agent image store); node "": the server's own. */
export function useNodeImages(node: string, enabled = true) {
  const every = useSetting("ui.cache.refresh_interval");
  return useQuery({ queryKey: [...ck.images, node], queryFn: () => cache.images(node || undefined), enabled, refetchInterval: every, staleTime: 10_000 });
}

/**
 * That machine's image prune as it runs (images.prune events on the instance
 * topic, whoever started it), or the last one's end. Its end refetches the list.
 */
export function useImagePrune(node: string): ImagePruneProgress | null {
  const qc = useQueryClient();
  const [p, setP] = useState<ImagePruneProgress | null>(null);
  useTopic("instance", (ev) => {
    if (ev.kind !== "images.prune" || ev.payload.case !== "json") return;
    const next = parseJsonBytes<ImagePruneProgress>(ev.payload.value);
    if (!next || (next.node ?? "") !== node) return;
    setP(next);
    if (next.state !== "running") void qc.invalidateQueries({ queryKey: ck.images });
  });
  return p;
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
