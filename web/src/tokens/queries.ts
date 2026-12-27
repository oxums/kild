// Query keys, hooks and cache writers for tokens and trust rules. Every write
// (create, rotate, revoke, rule changes) updates the cache in place, so the
// list animates the change at once instead of refetching.
import { useQueries, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { tokensApi } from "./api";
import type { Token, Trust } from "./types";

export const tk = {
  all: ["tokens"] as const,
  list: ["tokens", "list"] as const,
  options: ["tokens", "options"] as const,
  trusts: (projectId: string) => ["tokens", "trusts", projectId] as const,
  device: (code: string) => ["tokens", "device", code] as const,
};

export function useTokens() {
  return useQuery({ queryKey: tk.list, queryFn: () => tokensApi.list() });
}

/**
 * Keeps the token list live: a token's first use shows at once (token.used
 * comes for the first one only), and tokens made or revoked elsewhere. After a
 * lost connection, and on coming back to this window from the agent, the list
 * is read again: later uses have no event.
 */
export function useTokensLive() {
  const qc = useQueryClient();
  useQuery({ queryKey: tk.list, queryFn: () => tokensApi.list(), refetchOnWindowFocus: "always" });
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") void qc.invalidateQueries({ queryKey: tk.list });
    was.current = status;
  }, [status, qc]);
  useTopic("user", (ev) => {
    if (!ev.kind.startsWith("token.")) return;
    const used = ev.kind === "token.used" && ev.payload.case === "json" ? parseJsonBytes<Pick<Token, "lastUsedAt" | "lastUsedIp">>(ev.payload.value) : undefined;
    if (used) qc.setQueryData<Token[]>(tk.list, (list) => list?.map((t) => (t.id === ev.id ? { ...t, ...used } : t)));
    else void qc.invalidateQueries({ queryKey: tk.list });
  });
}

export function useTokenOptions() {
  return useQuery({ queryKey: tk.options, queryFn: () => tokensApi.options(), staleTime: 5 * 60_000 });
}

export function useTrusts(projectId: string | undefined) {
  return useQuery({ queryKey: tk.trusts(projectId ?? ""), queryFn: () => tokensApi.trusts(projectId!), enabled: !!projectId });
}

/** The trust rules of several projects (the federated tokens' group names); one request per distinct project. */
export function useTrustsOf(projectIds: string[]) {
  return useQueries({
    queries: projectIds.map((pid) => ({ queryKey: tk.trusts(pid), queryFn: () => tokensApi.trusts(pid), staleTime: 60_000 })),
    combine: (rs) => new Map(rs.flatMap((r) => r.data ?? []).map((t) => [t.id, t])),
  });
}

/** Replaces tokens by id (or adds them on top: the list is newest first). */
export function putTokens(qc: QueryClient, ...items: Token[]) {
  qc.setQueryData<Token[]>(tk.list, (list) => {
    if (!list) return list;
    let next = list.slice();
    for (const t of items) {
      const i = next.findIndex((x) => x.id === t.id);
      if (i >= 0) next[i] = t;
      else next = [t, ...next];
    }
    return next;
  });
}

export function putTrust(qc: QueryClient, t: Trust) {
  qc.setQueryData<Trust[]>(tk.trusts(t.projectId), (list) => {
    if (!list) return list;
    const i = list.findIndex((x) => x.id === t.id);
    if (i < 0) return [...list, t];
    const next = list.slice();
    next[i] = t;
    return next;
  });
}

export function dropTrust(qc: QueryClient, projectId: string, id: string) {
  qc.setQueryData<Trust[]>(tk.trusts(projectId), (list) => list?.filter((x) => x.id !== id));
}
