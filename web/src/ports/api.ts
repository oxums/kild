// The seam of "run on one server, open the port on another" (core/api
// ops_ports_via.go and ops_ports_switch.go, D436 to D438): which servers a
// public port could open on, tried from outside, and Switch. Where a port opens
// is `via` at the port in the service's settings. Live: routes.status and
// port.switch.updated on env.<id>. ?mock=1 uses ./mock.ts.
import { queryOptions, useQuery } from "@tanstack/react-query";
import * as sdk from "@/gen/api/sdk.gen";
import type { PortServer, PortSwitch, SuggestedPort, SuggestedPorts } from "@/gen/api/types.gen";
import type { ApiError } from "@/api/api";
import { getSetting, useSetting } from "@/settings/store";
import { backendOf, o } from "@/traces/http";

export type { PortServer, PortSwitch, SuggestedPort, SuggestedPorts };
export type Proto = "tcp" | "udp";
export interface PortServers {
  /** Best first. */
  items: PortServer[];
  /** The service runs, so Switch can take it along. */
  running: boolean;
}

export interface PortsApi {
  /** The ports it could publish, with where each comes from, and which one to fill in (D507). Wakes nothing. */
  suggested(resourceId: string): Promise<SuggestedPorts>;
  /** port 0: one that is not picked yet. again: earlier answers do not count. */
  servers(resourceId: string, kind: Proto, port: number, again?: boolean): Promise<PortServers>;
  /** Without confirm the server says what it means and changes nothing (428), unless only the port is left to do. */
  switchTo(resourceId: string, kind: Proto, port: number, to: string, confirm: boolean): Promise<PortSwitch>;
}

const live: PortsApi = {
  suggested: async (id) => (await sdk.suggestResourcePorts({ ...o, path: { id } })).data,
  servers: async (id, kind, port, again) => (await sdk.listPortServers({ ...o, path: { id }, query: { kind, port, check: again || undefined } })).data,
  switchTo: async (id, kind, port, to, confirm) => (await sdk.switchPortServer({ ...o, path: { id, kind, port }, body: { to }, query: { confirm: confirm || undefined } })).data,
};

const b = backendOf<PortsApi>(live, () => import("./mock").then((m) => m.mockPorts()));
/** Use this, never `live` or the mock directly. */
export const portsApi = b.api;
/** Tests: replace the backend. */
export const setPortsApi = b.setOverride;

export const portServersKey = (resourceId: string, kind: Proto, port: number) => ["port-servers", resourceId, kind, port] as const;

/** Asked again each time somebody looks: the server keeps its answers for net.ports.via.check_age. again: those do not count. */
export const portServersQuery = (resourceId: string, kind: Proto, port: number, again?: boolean) =>
  queryOptions({ queryKey: portServersKey(resourceId, kind, port), queryFn: () => portsApi.servers(resourceId, kind, port, again), staleTime: 0, retry: false });

export const usePortServers = (resourceId: string | undefined, kind: Proto, port: number, on: boolean) => useQuery({ ...portServersQuery(resourceId ?? "", kind, port), enabled: on && !!resourceId });

/** An answer is good for as long as an open form waits before it asks again. */
export const suggestedPortsQuery = (resourceId: string) => {
  const poll = getSetting("ui.forms.domains.ports_poll");
  return queryOptions({ queryKey: ["ports-suggested", resourceId], queryFn: () => portsApi.suggested(resourceId), staleTime: poll, gcTime: poll, retry: false });
};

/** Only for a form that is open: it keeps asking. An older server has no such route and is asked once. */
export const useSuggestedPorts = (resourceId: string | undefined) => {
  const poll = useSetting("ui.forms.domains.ports_poll");
  return useQuery({ ...suggestedPortsQuery(resourceId ?? ""), enabled: !!resourceId, refetchInterval: (q) => (poll > 0 && (q.state.error as ApiError | null)?.status !== 404 ? poll : false) });
};
