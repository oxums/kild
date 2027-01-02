// HTTP addresses (core/api/ops_tcphttp.go, docs/31): a public TCP or UDP port
// carried over HTTPS. Like share links they take effect at once, outside the draft.
// Live: tcphttp.updated on env.<id> (subject: the address), sent on every
// change and, while an address is in use, with its counters. signIn and serving
// come from the service's policy and applied ports, so those events count too.
import { queryOptions, useQuery, useQueryClient } from "@tanstack/react-query";
import { envQuery } from "@/api/queries";
import * as sdk from "@/gen/api/sdk.gen";
import type { TcpAddressCreate, TcpAddressDetail, TcpAddressView, TcpClient } from "@/gen/api/types.gen";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { useTopic } from "@/live/LiveProvider";
import { arr, backendOf, o } from "@/traces/http";
import { appliedPorts } from "./logic";

export interface TcpHttpApi {
  list(envId: string): Promise<TcpAddressView[]>;
  get(id: string): Promise<TcpAddressDetail>;
  create(resourceId: string, body: TcpAddressCreate): Promise<TcpAddressView>;
  update(id: string, body: { disabled?: boolean; note?: string }): Promise<TcpAddressView>;
  /** The UI asks first, so it confirms. */
  revoke(id: string): Promise<void>;
  client(): Promise<TcpClient>;
}

const live: TcpHttpApi = {
  list: async (id) => arr((await sdk.listTcpAddresses({ ...o, path: { id } })).data),
  get: async (id) => (await sdk.getTcpAddress({ ...o, path: { id } })).data,
  create: async (id, body) => (await sdk.createTcpAddress({ ...o, path: { id }, body })).data,
  update: async (id, body) => (await sdk.updateTcpAddress({ ...o, path: { id }, body })).data,
  revoke: async (id) => void (await sdk.revokeTcpAddress({ ...o, path: { id }, query: { confirm: true } })),
  client: async () => (await sdk.getTcpClient(o)).data,
};

const b = backendOf<TcpHttpApi>(live, () => import("@/mock/tcphttp").then((m) => m.mockTcpHttp()));
export const tcpHttpApi = b.api;
/** Tests: replace the backend. */
export const setTcpHttpApi = b.setOverride;

export const tcpKey = {
  lists: ["tcphttp", "list"] as const,
  /** Every address of the environment: one query feeds each service's rows. */
  list: (envId: string) => ["tcphttp", "list", envId] as const,
  one: (id: string) => ["tcphttp", "one", id] as const,
  client: ["tcphttp", "client"] as const,
  platform: ["tcphttp", "platform"] as const,
};

export const tcpListQuery = (envId: string) => queryOptions({ queryKey: tcpKey.list(envId), queryFn: () => tcpHttpApi.list(envId) });

/** What an address's signIn and serving depend on: the policy's secrets, an applied change, a finished deployment. */
const moves = (ev: Event, resourceId: string) =>
  ev.kind === "revision.created" ||
  (ev.kind === "access.updated" && ev.id === resourceId) ||
  (ev.payload.case === "status" && ev.payload.value.resourceId === resourceId && ev.payload.value.state === "active");

/** A resource's addresses, newest first, kept fresh by live events. */
export function useTcpAddresses(envId: string | undefined, resourceId: string | undefined) {
  const qc = useQueryClient();
  const on = !!envId && !!resourceId;
  useTopic(on ? `env.${envId}` : null, (ev) => {
    const own = ev.kind === "tcphttp.updated";
    if (!own && !moves(ev, resourceId!)) return;
    // cancelRefetch false: a burst of events sends one request.
    void qc.invalidateQueries({ queryKey: tcpKey.list(envId!) }, { cancelRefetch: false });
    if (own) void qc.invalidateQueries({ queryKey: tcpKey.one(ev.id) }, { cancelRefetch: false });
  });
  const q = useQuery({ ...tcpListQuery(envId ?? ""), enabled: on });
  return { list: (q.data ?? []).filter((a) => a.resourceId === resourceId), error: q.data ? null : q.error, pending: q.isPending, retry: () => q.refetch() };
}

/** The public TCP and UDP ports (portId) of the resource's applied settings; undefined until known. */
export function useAppliedPorts(envId: string | undefined, resourceId: string | undefined) {
  return useQuery({ ...envQuery(envId ?? ""), enabled: !!envId && !!resourceId, select: (v) => appliedPorts(v, resourceId!) }).data;
}
