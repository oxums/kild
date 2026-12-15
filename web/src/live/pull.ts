// Image pulls of starting deployments (D83), kept outside the query cache: they
// tick twice a second, and only the pull card and the canvas status line read them.
import { useSyncExternalStore } from "react";
import type { ImagePull } from "@/api/types";
import type { ImagePull as ImagePullPb } from "@/gen/kild/live/v1/live_pb";

const pulls = new Map<string, ImagePull>();
const listeners = new Set<() => void>();

export const pullStore = {
  get: (deploymentId: string) => pulls.get(deploymentId),
  put(p: ImagePull) {
    pulls.set(p.deploymentId, p);
    for (const l of listeners) l();
  },
  /** A fetched state, unless a live one already arrived (it is newer). */
  seed(p: ImagePull) {
    if (!pulls.has(p.deploymentId)) pullStore.put(p);
  },
  subscribe(fn: () => void) {
    listeners.add(fn);
    return () => void listeners.delete(fn);
  },
};

/** The pull of one deployment, re-rendering on its updates. */
export function usePull(deploymentId: string | undefined): ImagePull | undefined {
  return useSyncExternalStore(pullStore.subscribe, () => (deploymentId ? pulls.get(deploymentId) : undefined));
}

export function fromPullEvent(p: ImagePullPb): ImagePull {
  return {
    deploymentId: p.deploymentId,
    resourceId: p.resourceId,
    image: p.image,
    phase: p.phase as ImagePull["phase"],
    doneBytes: Number(p.doneBytes),
    totalBytes: Number(p.totalBytes),
    layersUnknown: p.layersUnknown,
    bytesPerSec: p.bytesPerSec,
    etaMs: Number(p.etaMs),
    layers: p.layers.map((l) => ({ id: l.id, status: l.status as ImagePull["layers"][number]["status"], current: Number(l.current), total: Number(l.total) })),
    cached: p.cached,
    startedAtMs: Number(p.startedAtMs),
    finishedAtMs: p.finishedAtMs ? Number(p.finishedAtMs) : undefined,
    error: p.error || undefined,
    reason: (p.reason || undefined) as ImagePull["reason"],
  };
}
