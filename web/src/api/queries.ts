// Query keys and hooks. The live sync (src/live/sync.ts) patches these caches
// from events, so components never poll.
import { queryOptions, useQuery } from "@tanstack/react-query";
import { api } from "./api";
import type { Author, EnvironmentView, ID, Resource } from "./types";

export const qk = {
  session: ["session"] as const,
  projects: ["projects"] as const,
  env: (envId: ID) => ["env", envId] as const,
  deployments: (resourceId: ID) => ["deployments", resourceId] as const,
  variables: (resourceId: ID) => ["variables", resourceId] as const,
  metrics: (resourceId: ID, range: string) => ["metrics", resourceId, range] as const,
  activity: (projectId: ID) => ["activity", projectId] as const,
  buildPlan: (projectId: ID, repo: string, branch: string) => ["build-plan", projectId, repo, branch] as const,
  domainDns: (host: string, target: string) => ["domain-dns", host, target] as const,
  domainAvailable: (host: string, envId?: string, resourceId?: string) => ["domain-available", host, envId ?? "", resourceId ?? ""] as const,
  deploymentSpec: (deploymentId: ID) => ["deployment-spec", deploymentId] as const,
  deploymentPull: (deploymentId: ID) => ["deployment-pull", deploymentId] as const,
  components: ["components"] as const,
  /** GET /v1/resources/{id}/backends (D136). */
  backends: (resourceId: ID) => ["backends", resourceId] as const,
  component: (id: ID) => ["component", id] as const,
};

export const sessionQuery = queryOptions({ queryKey: qk.session, queryFn: () => api.session(), staleTime: 60_000 });
export const projectsQuery = queryOptions({ queryKey: qk.projects, queryFn: () => api.projects(), staleTime: 30_000 });
export const envQuery = (envId: ID) =>
  queryOptions({ queryKey: qk.env(envId), queryFn: () => api.environmentView(envId), staleTime: Infinity });

export function useProjects() {
  return useQuery(projectsQuery);
}

export function useEnvironmentView(envId: ID) {
  return useQuery(envQuery(envId));
}

/** One resource's slice. Re-renders only when that resource changes (structural sharing). */
export function useResource(envId: ID, resourceId: ID | undefined): Resource | undefined {
  return useQuery({
    ...envQuery(envId),
    select: (v: EnvironmentView) => v.resources.find((r) => r.id === resourceId),
  }).data;
}

/** Ids of resources with staged changes, as a stable string for cheap comparisons. */
export function useStagedIds(envId: ID): Set<ID> {
  const key = useQuery({
    ...envQuery(envId),
    select: (v: EnvironmentView) => [...new Set(v.changeset?.changes.map((c) => c.resourceId) ?? [])].sort().join(","),
  }).data;
  return new Set(key ? key.split(",") : []);
}

export function useChangeset(envId: ID) {
  return useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.changeset }).data ?? null;
}

/** enabled=false for a service that was never deployed (e.g. only staged): the server has no deployments to list. */
export function useDeployments(resourceId: ID, enabled = true) {
  return useQuery({ queryKey: qk.deployments(resourceId), queryFn: () => api.deployments(resourceId), enabled });
}

/** The container backends a resource can run on (D136); refetched on mount and after a binding is staged. */
export const backendsQuery = (resourceId: ID) => queryOptions({ queryKey: qk.backends(resourceId), queryFn: () => api.backends(resourceId) });

export function useVariables(resourceId: ID) {
  return useQuery({ queryKey: qk.variables(resourceId), queryFn: () => api.variables(resourceId) });
}

export interface OtherDraft {
  authorId: ID;
  /** Name, initials, colour and avatar, sent by the server with every draft. */
  author?: Author;
  count: number;
}

const NO_DRAFTS: OtherDraft[] = [];

/**
 * Other people's staged drafts in this environment (presence hint, e.g. "Grace has 3 staged changes").
 * The server sends each draft's author with it (snapshot and live events), so no users list is needed.
 */
export function useOtherDrafts(envId: ID): OtherDraft[] {
  return (
    useQuery({
      ...envQuery(envId),
      select: (v: EnvironmentView) =>
        (v.otherDrafts ?? []).map((d): OtherDraft => ({ authorId: d.authorId ?? d.author?.id ?? d.id, author: d.author, count: d.changes.length })),
    }).data ?? NO_DRAFTS
  );
}
