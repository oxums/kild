// The seam of "run on one server, open the port on another" (core/api
// ops_ports_via.go and ops_ports_switch.go, D436 to D438): which servers a
// public port could open on, tried from outside, and Switch. Where a port opens
// is `via` at the port in the service's settings. Live: routes.status and
// port.switch.updated on env.<id>. ?mock=1 uses ./mock.ts.
import { queryOptions, useQuery } from "@tanstack/react-query";
import * as sdk from "@/gen/api/sdk.gen";
import type { PortServer, PortSwitch } from "@/gen/api/types.gen";
import { backendOf, o } from "@/traces/http";

export type { PortServer, PortSwitch };
export type Proto = "tcp" | "udp";
export interface PortServers {
  /** Best first. */
  items: PortServer[];
  /** The service runs, so Switch can take it along. */
  running: boolean;
}

export interface PortsApi {
  /** port 0: one that is not picked yet. again: earlier answers do not count. */
  servers(resourceId: string, kind: Proto, port: number, again?: boolean): Promise<PortServers>;
  /** Without confirm the server says what it means and changes nothing (428), unless only the port is left to do. */
  switchTo(resourceId: string, kind: Proto, port: number, to: string, confirm: boolean): Promise<PortSwitch>;
}

const live: PortsApi = {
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
