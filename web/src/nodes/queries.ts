// Query cache and live updates of the Nodes page: one list request, read again
// on every node.changed (the event says only that something changed) and after
// a reconnect. The numbers in the bars move with each heartbeat without an
// event, so the open page reads the list again every cluster.heartbeat.interval.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { sessionQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { ensureAllDefs, useResolvedSetting, useSetting } from "@/settings/store";
import { nodesApi, SERVER, type MeshOverview, type MeshPath, type Node, type NodeList } from "./api";
import { swapFileBusy } from "./swap-logic";

export const nk = {
  /** Everything about nodes: what node.changed makes old. */
  all: ["nodes"] as const,
  list: ["nodes", "list"] as const,
  token: (id: string) => ["nodes", "token", id] as const,
  /** The network between them, and one machine's part of it. */
  mesh: ["nodes", "mesh"] as const,
  /** Which processors' images each machine runs. */
  emulation: ["nodes", "emulation"] as const,
  memoryOf: (node: string) => ["nodes", "memory", node] as const,
  meshOf: (node: string) => ["nodes", "mesh", node] as const,
};

/** undefined until the session is known. Nodes are for instance admins. */
export function useIsAdmin(): boolean | undefined {
  const role = useQuery(sessionQuery).data?.user.role;
  return role === undefined ? undefined : role === "owner" || role === "admin";
}

export const useNodeList = (enabled: boolean) => useQuery({ queryKey: nk.list, queryFn: () => nodesApi.list(), enabled, retry: false });

/** The nodes that joined, for filters on other admin pages. Empty for others, while it loads, and with one machine. */
export function useJoinedNodes(): Node[] {
  return useNodeList(useIsAdmin() === true).data?.nodes.filter((n) => n.id !== SERVER) ?? [];
}

/** The network between machines; node: only that one's paths. Ask with two machines or more: before that there is none. */
export const useMesh = (enabled: boolean, node = "") => useQuery({ queryKey: nk.meshOf(node), queryFn: () => nodesApi.mesh(node || undefined), enabled, retry: false });

/** Which other processors' images each machine runs. */
export const useEmulation = (enabled: boolean) => useQuery({ queryKey: nk.emulation, queryFn: () => nodesApi.emulation(), enabled, retry: false });

/** A machine's memory and swap, read again as often as the numbers in its bars. */
export function useNodeMemory(node: string, enabled: boolean) {
  const beat = useResolvedSetting("cluster.heartbeat.interval")?.value;
  const poll = useSetting("ui.nodes.emulation_poll");
  const every = typeof beat === "number" && beat >= 1000 ? beat : false;
  return useQuery({ queryKey: nk.memoryOf(node), queryFn: () => nodesApi.memory(node), enabled, retry: false, refetchInterval: (q) => (swapFileBusy(q.state.data?.swapFile) ? poll : every) });
}

/** Keeps every nodes query current while mounted. */
export function useNodesLive(enabled: boolean) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (enabled && status === "open" && was.current !== "open" && was.current !== "connecting") void queryClient.invalidateQueries({ queryKey: nk.all });
    was.current = status;
  }, [status, enabled]);
  useTopic(enabled ? "nodes" : null, (ev) => {
    if (ev.kind === "node.changed") void queryClient.invalidateQueries({ queryKey: nk.all });
    else if (ev.kind === "mesh.changed") void queryClient.invalidateQueries({ queryKey: nk.mesh });
  });
  const beat = useResolvedSetting("cluster.heartbeat.interval")?.value;
  useEffect(() => {
    if (enabled) void ensureAllDefs();
  }, [enabled]);
  useEffect(() => {
    if (!enabled || typeof beat !== "number" || beat < 1000) return;
    const t = setInterval(() => {
      if (!document.hidden) void queryClient.invalidateQueries({ queryKey: nk.list });
    }, beat);
    return () => clearInterval(t);
  }, [enabled, beat]);
}

/** Puts a machine an action answered with into the cached list, before the event comes. */
export function putNode(n: Node) {
  queryClient.setQueryData<NodeList>(nk.list, (l) => l && { ...l, nodes: l.nodes.map((x) => (x.id === n.id ? n : x)) });
}
export const dropNode = (id: string) => queryClient.setQueryData<NodeList>(nk.list, (l) => l && { ...l, nodes: l.nodes.filter((x) => x.id !== id) });

/** Changes a path wherever it is listed: what an action answered, before the event comes. */
export const putPath = (id: string, to: (was: MeshPath) => MeshPath) => queryClient.setQueriesData<MeshOverview>({ queryKey: nk.mesh }, (o) => o && { ...o, paths: o.paths.map((x) => (x.id === id ? to(x) : x)) });
export const readMesh = () => queryClient.invalidateQueries({ queryKey: nk.mesh });
