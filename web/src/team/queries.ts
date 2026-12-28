// Query keys and hooks of the team screens. Writes update the caches in place
// (rows animate at once); live events and window focus refetch the rest.
import { queryOptions, useQuery, type QueryClient } from "@tanstack/react-query";
import { useTopic } from "@/live/LiveProvider";
import { pk } from "@/peers/keys";
import { teamApi, type MemberScope } from "./api";

export const tm = {
  all: ["team"] as const,
  workspaces: ["team", "workspaces"] as const,
  members: (scope: MemberScope, id: string) => ["team", "members", scope, id] as const,
  users: ["team", "users"] as const,
  owned: (userId: string) => ["team", "owned", userId] as const,
  leftovers: ["team", "leftovers"] as const,
  invites: (ws: string) => ["team", "invites", ws] as const,
  grants: (cid: string) => ["team", "grants", cid] as const,
  quota: (ws: string) => ["team", "quota", ws] as const,
  ssoOptions: ["team", "sso", "options"] as const,
  providers: ["team", "sso", "providers"] as const,
  policy: ["team", "sso", "policy"] as const,
  identities: ["team", "identities"] as const,
};

const focus = { refetchOnWindowFocus: true } as const;

export const useWorkspaces = () => useQuery({ queryKey: tm.workspaces, queryFn: () => teamApi.workspaces(), staleTime: 30_000 });
export const useMembers = (scope: MemberScope, id: string | undefined) =>
  useQuery({ queryKey: tm.members(scope, id ?? ""), queryFn: () => teamApi.members(scope, id!), enabled: !!id, ...focus });
export const useTeamUsers = (enabled = true) => useQuery({ queryKey: tm.users, queryFn: () => teamApi.users(), enabled, ...focus });
export const useLeftovers = () => useQuery({ queryKey: tm.leftovers, queryFn: () => teamApi.leftovers(), ...focus });
export const useInvites = (ws: string | undefined) => useQuery({ queryKey: tm.invites(ws ?? ""), queryFn: () => teamApi.invites(ws), enabled: !!ws, ...focus });
export const useGrants = (cid: string, enabled = true) => useQuery({ queryKey: tm.grants(cid), queryFn: () => teamApi.grants(cid), enabled, retry: false });
export const useQuota = (ws: string | undefined) => useQuery({ queryKey: tm.quota(ws ?? ""), queryFn: () => teamApi.quota(ws!), enabled: !!ws, ...focus });
export const ssoOptionsQuery = queryOptions({ queryKey: tm.ssoOptions, queryFn: () => teamApi.ssoOptions(), staleTime: 60_000, retry: 1 });
export const useSsoOptions = () => useQuery(ssoOptionsQuery);
export const useProviders = (enabled = true) => useQuery({ queryKey: tm.providers, queryFn: () => teamApi.providers(), enabled, ...focus });
export const usePolicy = (enabled = true) => useQuery({ queryKey: tm.policy, queryFn: () => teamApi.policy(), enabled, ...focus });
export const useIdentities = () => useQuery({ queryKey: tm.identities, queryFn: () => teamApi.identities(), ...focus });

/** Replaces an item by key (or appends it) in a cached list. */
export function upsert<T>(qc: QueryClient, key: readonly unknown[], item: T, same: (a: T) => boolean, prepend = false) {
  qc.setQueryData<T[]>(key, (list) => {
    if (!list) return list;
    const i = list.findIndex(same);
    if (i < 0) return prepend ? [item, ...list] : [...list, item];
    const next = list.slice();
    next[i] = item;
    return next;
  });
}

export function drop<T>(qc: QueryClient, key: readonly unknown[], same: (a: T) => boolean) {
  qc.setQueryData<T[]>(key, (list) => list?.filter((x) => !same(x)));
}

/**
 * Live: invite.* and member events on workspace.<id>, sso.* on instance.
 * Payload shapes vary, so each event just refetches the affected list (cheap: one query each).
 */
export function useTeamLive(qc: QueryClient, workspaceId: string | undefined) {
  useTopic(workspaceId ? `workspace.${workspaceId}` : null, (ev) => {
    if (ev.kind.startsWith("invite.")) void qc.invalidateQueries({ queryKey: tm.invites(workspaceId!) });
    if (ev.kind.startsWith("member.") || ev.kind === "invite.accepted") void qc.invalidateQueries({ queryKey: ["team", "members"] });
  });
  useTopic("instance", (ev) => {
    if (ev.kind === "sso.policy") void qc.invalidateQueries({ queryKey: tm.policy });
    if (ev.kind.startsWith("sso.provider.") || ev.kind.startsWith("peer.")) {
      void qc.invalidateQueries({ queryKey: tm.providers });
      void qc.invalidateQueries({ queryKey: tm.ssoOptions });
      void qc.invalidateQueries({ queryKey: pk.all }); // who is connected to the main instance
    }
  });
}
