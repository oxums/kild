// Query cache and live updates of the Nodes page: one list request, read again
// on every node.changed (the event says only that something changed) and after
// a reconnect. The numbers in the bars move with each heartbeat without an
// event, so the open page reads the list again every cluster.heartbeat.interval.
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { sessionQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { ensureAllDefs, useResolvedSetting } from "@/settings/store";
import { nodesApi, SERVER, type Node, type NodeList } from "./api";

export const nk = {
  /** Everything about nodes: what node.changed makes old. */
  all: ["nodes"] as const,
  list: ["nodes", "list"] as const,
  token: (id: string) => ["nodes", "token", id] as const,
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
