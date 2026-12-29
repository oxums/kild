// Query cache and live updates of errors. Everything of a project sits under
// one key: issues.changed (at most once a second) and a reconnect read again
// what is on screen, and mark the rest old. issues.sdk.changed does the same
// for a service's key and counts, or for the source maps of a deployment.
import { useInfiniteQuery, useQuery, type InfiniteData } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import type { Deployment, DeploymentState } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { issuesApi, type IssueQuery } from "./api";
import { TEST_TYPE } from "./sdk";
import type { DeploymentIssues, IssueDetail, IssueKeyView, IssuePage, IssueView } from "./types";

export const ik = {
  all: (projectId: string) => ["issues", projectId] as const,
  lists: (projectId: string) => ["issues", projectId, "list"] as const,
  list: (projectId: string, q: IssueQuery) => ["issues", projectId, "list", q] as const,
  one: (projectId: string, id: string) => ["issues", projectId, "one", id] as const,
  events: (projectId: string, id: string) => ["issues", projectId, "events", id] as const,
  deployment: (projectId: string, id: string, state: DeploymentState) => ["issues", projectId, "deployment", id, state] as const,
  key: (projectId: string, service: string) => ["issues", projectId, "key", service] as const,
  maps: (projectId: string, deployment: string) => ["issues", projectId, "maps", deployment] as const,
  test: (projectId: string, service: string) => ["issues", projectId, "test", service] as const,
};

const live = { staleTime: Infinity, refetchOnMount: "always" } as const;

export const useIssues = (projectId: string, q: IssueQuery) =>
  useInfiniteQuery({
    queryKey: ik.list(projectId, q),
    queryFn: ({ pageParam }) => issuesApi.list(projectId, { ...q, after: pageParam }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (p) => p.next,
    // Another filter keeps what is shown until its own answer comes.
    placeholderData: (before, old) => (old?.queryKey[1] === projectId ? before : undefined),
    ...live,
  });
export const useIssue = (projectId: string, id: string | undefined, enabled: boolean) =>
  useQuery({ queryKey: ik.one(projectId, id ?? ""), queryFn: () => issuesApi.get(projectId, id!), enabled, retry: false, ...live });
export const useIssueEvents = (projectId: string, id: string) =>
  useInfiniteQuery({
    queryKey: ik.events(projectId, id),
    queryFn: ({ pageParam }) => issuesApi.events(projectId, id, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (p) => p.next,
    ...live,
  });
export const useDeploymentIssues = (projectId: string | undefined, d: Deployment, enabled: boolean) =>
  useQuery({
    // Read again as it goes on: only then it has a time it went live.
    queryKey: ik.deployment(projectId ?? "", d.id, d.state),
    queryFn: () => issuesApi.ofDeployment(d.id),
    enabled: enabled && !!projectId,
    placeholderData: (before, old) => (old?.queryKey[3] === d.id ? before : undefined),
    ...live,
  });

/** How a service takes errors from SDKs, and what arrived. */
export const useErrorsKey = (projectId: string | undefined, service: string, enabled = true) =>
  useQuery({ queryKey: ik.key(projectId ?? "", service), queryFn: () => issuesApi.key(service), enabled: enabled && !!projectId, retry: false, ...live });
export const keepKey = (projectId: string, service: string, v: IssueKeyView) => queryClient.setQueryData(ik.key(projectId, service), v);
export const useSourceMaps = (projectId: string | undefined, deployment: string, enabled = true) =>
  useQuery({ queryKey: ik.maps(projectId ?? "", deployment), queryFn: () => issuesApi.sourceMaps(deployment), enabled: enabled && !!projectId, retry: false, ...live });
/** The service's test error, or null. It is read again as errors arrive, like the lists. */
export const testQuery = (projectId: string, service: string) => ({
  queryKey: ik.test(projectId, service),
  queryFn: () => issuesApi.list(projectId, { service, kind: "sdk", status: "all", sort: "last", q: TEST_TYPE }).then((p) => p.items.find((i) => i.type === TEST_TYPE) ?? null),
  ...live,
});

type Pages = InfiniteData<IssuePage, string | undefined>;

/** Everything about the project's errors that any list or sheet has loaded. */
export function cachedIssues(projectId: string): IssueView[] {
  const lists = queryClient.getQueriesData<Pages>({ queryKey: ik.lists(projectId) });
  return lists.flatMap(([, d]) => d?.pages.flatMap((p) => p.items) ?? []);
}

export const readAgain = (projectId: string) => queryClient.invalidateQueries({ queryKey: ik.all(projectId) });

/**
 * Shows a change before the server has answered. A row that leaves its list is
 * counted where it goes. gone: deleted, or merged into another one.
 */
export async function showNow(projectId: string, next: Map<string, IssueView | null>) {
  // An answer already on its way would bring the old state back.
  await queryClient.cancelQueries({ queryKey: ik.all(projectId) });
  for (const [key, d] of queryClient.getQueriesData<Pages>({ queryKey: ik.lists(projectId) })) {
    if (!d) continue;
    const status = (key[3] as IssueQuery).status;
    const counts = { ...d.pages[0]!.counts };
    const pages = d.pages.map((p) => ({
      ...p,
      items: p.items.flatMap((i) => {
        const x = next.get(i.id);
        if (x === undefined) return [i];
        counts[i.status]--;
        if (!x) return [];
        counts[x.status]++;
        return !status || status === "all" || status === x.status ? [x] : [];
      }),
    }));
    queryClient.setQueryData<Pages>(key, { ...d, pages: pages.map((p) => ({ ...p, counts })) });
  }
  queryClient.setQueriesData<DeploymentIssues>({ queryKey: ["issues", projectId, "deployment"] }, (d) => d && { ...d, items: d.items.flatMap((i) => (next.has(i.id) ? (next.get(i.id) ?? []) : i)) });
  for (const [id, x] of next) if (x) queryClient.setQueryData<IssueDetail>(ik.one(projectId, id), (d) => d && { ...d, ...x });
}

/** Events that were taken: a page, a sheet and a badge may all listen, and once is enough. */
const taken = new WeakSet<object>();

export function useIssuesLive(projectId: string | undefined) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (projectId && status === "open" && was.current !== "open" && was.current !== "connecting") void readAgain(projectId);
    was.current = status;
  }, [status, projectId]);
  useTopic(projectId ? `project.${projectId}.issues` : null, (ev) => {
    if (!projectId || ev.payload.case !== "json" || taken.has(ev)) return;
    taken.add(ev);
    if (ev.kind === "issues.sdk.changed") {
      const { service, deployment } = parseJsonBytes<{ service?: string; deployment?: string }>(ev.payload.value);
      if (deployment) void queryClient.invalidateQueries({ queryKey: ik.maps(projectId, deployment) });
      else if (service) void queryClient.invalidateQueries({ queryKey: ik.key(projectId, service) });
      return;
    }
    if (ev.kind !== "issues.changed") return;
    const { ids } = parseJsonBytes<{ ids?: string[] }>(ev.payload.value);
    // Another one's sheet and its occurrences stay as they are. No ids: too many to name.
    void queryClient.invalidateQueries({
      queryKey: ik.all(projectId),
      predicate: ({ queryKey: k }) => k[2] !== "key" && k[2] !== "maps" && ((k[2] !== "one" && k[2] !== "events") || !ids?.length || ids.includes(k[3] as string)),
    });
  });
}
