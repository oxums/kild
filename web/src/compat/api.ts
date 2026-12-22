// Connection strings (core/api/ops_compat.go, docs/32): the deployed state,
// the keys and the traffic. Turning one on, off or public is a staged config
// change like any other (ops.ts); key operations act at once. Live:
// compat.updated on env.<id> (subject: the resource) when its keys changed.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { ApiError } from "@/api/api";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import * as sdk from "@/gen/api/sdk.gen";
import type { CompatKeyInBody, CompatRotation, CompatSecret, CompatTraffic, CompatView } from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";
import { getSetting, useSetting } from "@/settings/store";
import { backendOf, o } from "@/traces/http";

export interface CompatApi {
  get(id: string): Promise<CompatView>;
  traffic(id: string): Promise<CompatTraffic>;
  /** The values with a key's secret; without `key` the primary one. Needs manage permission; audited. */
  reveal(id: string, key?: string): Promise<CompatSecret>;
  createKey(id: string, body: CompatKeyInBody): Promise<CompatSecret>;
  rotate(id: string, redeploy: boolean): Promise<CompatRotation>;
  /** The UI asks first, so it confirms. */
  revoke(id: string, key: string, redeploy: boolean): Promise<CompatRotation>;
}

const live: CompatApi = {
  get: async (id) => (await sdk.getCompat({ ...o, path: { id } })).data,
  traffic: async (id) => (await sdk.getCompatTraffic({ ...o, path: { id } })).data,
  reveal: async (id, key) => (await sdk.revealCompat({ ...o, path: { id }, body: key ? { key } : {} })).data,
  createKey: async (id, body) => (await sdk.createCompatKey({ ...o, path: { id }, body })).data,
  rotate: async (id, redeploy) => (await sdk.rotateCompatKey({ ...o, path: { id }, body: { redeploy } })).data,
  revoke: async (id, key, redeploy) => (await sdk.revokeCompatKey({ ...o, path: { id, key }, query: { confirm: true, redeploy } })).data,
};

const b = backendOf<CompatApi>(live, () => import("@/mock/compat").then((m) => m.mockCompat()));
export const compatApi = b.api;
/** Tests: replace the backend. */
export const setCompatApi = b.setOverride;

export const compatKey = {
  view: (id: string) => ["compat", "view", id] as const,
  traffic: (id: string) => ["compat", "traffic", id] as const,
};

/** Staged but not deployed: the server has no such store or queue yet. */
export const notDeployed = (e: unknown) => e instanceof ApiError && e.status === 404;

/** A store's or queue's connection string as deployed, kept fresh by live events. */
export function useCompat(envId: string, id: string) {
  const qc = useQueryClient();
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    // cancelRefetch false: a burst of events sends one request.
    // routes.status: whether the outside address works, known a moment after the deploy.
    if ((ev.kind === "compat.updated" || ev.kind === "routes.status") && ev.id === id) void qc.invalidateQueries({ queryKey: compatKey.view(id) }, { cancelRefetch: false });
  });
  // A deploy changes it too, without an event of its own: the environment's new revision does.
  const revision = useQuery({ ...envQuery(envId), enabled: !!envId, select: (v: EnvironmentView) => v.environment.headRevision }).data;
  const read = useRef(revision);
  useEffect(() => {
    if (read.current !== undefined && revision !== read.current) void qc.invalidateQueries({ queryKey: compatKey.view(id) }, { cancelRefetch: false });
    read.current = revision;
  }, [qc, id, revision]);
  return useQuery({
    queryKey: compatKey.view(id),
    queryFn: () => compatApi.get(id),
    retry: (n, e) => !notDeployed(e) && n < 2,
    // Its first key is stored a moment after the deploy that turns it on.
    refetchInterval: (q) => (q.state.data?.enabled && !q.state.data.keys.length && getSetting("ui.kv.refresh")) || false,
  });
}

export function useCompatTraffic(id: string, kind: "kv" | "queue") {
  const refresh = useSetting(kind === "kv" ? "ui.kv.refresh" : "ui.queues.refresh");
  return useQuery({ queryKey: compatKey.traffic(id), queryFn: () => compatApi.traffic(id), refetchInterval: refresh > 0 ? refresh : false, retry: (n, e) => !notDeployed(e) && n < 2 });
}

export const refreshCompat = (id: string) => queryClient.invalidateQueries({ queryKey: compatKey.view(id) });

/** How long a revealed key stays on screen, in ms; 0 keeps it until it is hidden by hand. */
export const revealMs = () => getSetting("ui.compat.reveal_duration");
