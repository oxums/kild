// Which nodes fit now, asked again while it is on the screen.
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useMemo } from "react";
import { envQuery } from "@/api/queries";
import { useGpus } from "@/gpu/queries";
import { useDebounced } from "@/lib/debounced";
import { usePlacementOptions } from "@/nodes/placement-queries";
import { nodeName } from "@/nodes/placement-logic";
import { useIsAdmin } from "@/nodes/queries";
import { useSetting } from "@/settings/store";
import { needsApi, type Needs, type Scope } from "./api";
import { same } from "./logic";

export function useMatch(needs: Needs, scope: Scope, enabled = true) {
  const settled = useDebounced(needs, useSetting("ui.nodes.match_delay"));
  const q = useQuery({
    queryKey: ["needs", "match", scope, settled],
    queryFn: () => needsApi.match(settled, scope),
    enabled,
    placeholderData: keepPreviousData,
    refetchInterval: useSetting("ui.nodes.match_refresh"),
    gcTime: 0,
    retry: false,
  });
  return { ...q, /** The answer, or the error, is for what stands there now. */ fresh: !q.isPlaceholderData && same(settled, needs) };
}

export interface Known {
  nodes: string[];
  regions: string[];
  labels: string[];
  services: string[];
  volumes: string[];
  models: string[];
  /** Of nodes, services and volumes, by id. */
  names: ReadonlyMap<string, string>;
}

/** What can be picked. environment: for its services and volumes. */
export function useKnown(environment: string | undefined): Known & { count?: number } {
  const o = usePlacementOptions().data;
  const env = useQuery({ ...envQuery(environment ?? ""), enabled: !!environment }).data;
  const gpus = useGpus(useIsAdmin() === true).data;
  return useMemo(() => {
    const names = (v: readonly (string | undefined)[]) => [...new Set(v.flatMap((x) => x || []))].sort();
    const volume = (kind: string) => kind === "volume";
    return {
      count: o?.nodes.length || undefined,
      nodes: o?.nodes.map(nodeName) ?? [],
      regions: names(o?.nodes.map((n) => n.region) ?? []),
      labels: names(o?.nodes.flatMap((n) => n.labels ?? []) ?? []),
      services: names(env?.resources.filter((r) => !volume(r.kind)).map((r) => r.name) ?? []),
      volumes: names(env?.resources.filter((r) => volume(r.kind)).map((r) => r.name) ?? []),
      names: new Map([...(o?.nodes.map((n) => [n.id, nodeName(n)] as const) ?? []), ...(env?.resources.map((r) => [r.id, r.name] as const) ?? [])]),
      models: names(gpus?.flatMap((m) => m.gpus.map((g) => g.model)) ?? []),
    };
  }, [o, env, gpus]);
}
