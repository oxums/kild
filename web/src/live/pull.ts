// Image pulls of starting deployments (D83) and sandboxes (D150), kept outside the
// query cache: they tick twice a second, and only the pull card, the canvas status
// line and a booting sandbox read them. Keyed by deployment id, or by sandbox id
// (a sandbox.pull has no deployment; its resourceId is the sandbox).
import { useSyncExternalStore } from "react";
import type { ImagePull } from "@/api/types";
import type { ImagePull as ImagePullPb } from "@/gen/kild/live/v1/live_pb";
import type { PullState } from "@/gen/api/types.gen";

const pulls = new Map<string, ImagePull>();
const listeners = new Set<() => void>();
const keyOf = (p: ImagePull) => p.deploymentId || p.resourceId;

export const pullStore = {
  get: (id: string) => pulls.get(id),
  put(p: ImagePull) {
    pulls.set(keyOf(p), p);
    for (const l of listeners) l();
  },
  /** A fetched state, unless a live one already arrived (it is newer). */
  seed(p: ImagePull) {
    if (!pulls.has(keyOf(p))) pullStore.put(p);
  },
  subscribe(fn: () => void) {
    listeners.add(fn);
    return () => void listeners.delete(fn);
  },
};

/** The pull of one deployment or sandbox, re-rendering on its updates. */
export function usePull(id: string | undefined): ImagePull | undefined {
  return useSyncExternalStore(pullStore.subscribe, () => (id ? pulls.get(id) : undefined));
}

export function fromPullEvent(p: ImagePullPb): ImagePull {
  return {
    deploymentId: p.deploymentId,
    resourceId: p.resourceId,
    image: p.image,
    phase: p.phase as ImagePull["phase"],
    doneBytes: Number(p.doneBytes),
    totalBytes: Number(p.totalBytes),
    savedBytes: Number(p.savedBytes),
    savedFrom: p.savedFrom || undefined,
    layersUnknown: p.layersUnknown,
    bytesPerSec: p.bytesPerSec,
    etaMs: Number(p.etaMs),
    layers: p.layers.map((l) => ({ id: l.id, status: l.status as ImagePull["layers"][number]["status"], current: Number(l.current), total: Number(l.total), from: l.from || undefined })),
    cached: p.cached,
    to: p.to || undefined,
    startedAtMs: Number(p.startedAtMs),
    finishedAtMs: p.finishedAtMs ? Number(p.finishedAtMs) : undefined,
    error: p.error || undefined,
    reason: (p.reason || undefined) as ImagePull["reason"],
  };
}

/** A pull as the REST API returns it (GET /v1/deployments/{id}, a starting sandbox's `pull`). */
export function fromPullView(p: PullState): ImagePull {
  const { startedAt, finishedAt, layers, ...rest } = p;
  return { ...rest, layers: (layers ?? []) as ImagePull["layers"], startedAtMs: Date.parse(startedAt), finishedAtMs: finishedAt ? Date.parse(finishedAt) : undefined };
}
