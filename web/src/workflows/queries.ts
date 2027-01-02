// Query cache and live updates of workflows. Everything of a project sits under
// one key. workflows.changed comes up to four times a second: the open run is
// read again at once, the lists at most every ui.workflows.refresh_interval.
import { useInfiniteQuery, useQuery, type InfiniteData, type Query } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { getSetting } from "@/settings/store";
import { workflowsApi, type RunQuery } from "./api";
import type { WorkflowRun, WorkflowRunPage, WorkflowRunView } from "./types";

export const wk = {
  all: (projectId: string) => ["workflows", projectId] as const,
  overview: (projectId: string) => ["workflows", projectId, "overview"] as const,
  lists: (projectId: string) => ["workflows", projectId, "runs"] as const,
  list: (projectId: string, q: RunQuery) => ["workflows", projectId, "runs", q] as const,
  line: (projectId: string, service: string, workflow: string) => ["workflows", projectId, "line", service, workflow] as const,
  hook: (projectId: string, service: string, workflow: string) => ["workflows", projectId, "hook", service, workflow] as const,
  one: (projectId: string, run: string) => ["workflows", projectId, "one", run] as const,
  step: (projectId: string, run: string, position: number) => ["workflows", projectId, "step", run, position] as const,
};

const live = { staleTime: Infinity, refetchOnMount: "always" } as const;

export const overviewQuery = (projectId: string) => ({ queryKey: wk.overview(projectId), queryFn: () => workflowsApi.overview(projectId), ...live });
export const useOverview = (projectId: string) => useQuery({ ...overviewQuery(projectId), enabled: !!projectId });
export const useRuns = (projectId: string, q: RunQuery, enabled: boolean) =>
  useInfiniteQuery({
    queryKey: wk.list(projectId, q),
    queryFn: ({ pageParam }) => workflowsApi.runs(projectId, q, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (p) => p.next,
    // Another filter keeps what is shown until its own answer comes.
    placeholderData: (before, old) => (old?.queryKey[1] === projectId ? before : undefined),
    enabled,
    ...live,
  });
export const useRun = (projectId: string, run: string | undefined, enabled: boolean) =>
  useQuery({ queryKey: wk.one(projectId, run ?? ""), queryFn: () => workflowsApi.run(projectId, run!), enabled, retry: false, ...live });
/** Who waits for whom in a workflow with limits. */
export const useLine = (projectId: string, service: string, workflow: string, enabled: boolean) =>
  useQuery({ queryKey: wk.line(projectId, service, workflow), queryFn: () => workflowsApi.line(service, workflow), enabled, retry: false, ...live });
/** The webhook of a workflow: its address and its last calls. */
export const useHook = (projectId: string, service: string, workflow: string, enabled: boolean) =>
  useQuery({ queryKey: wk.hook(projectId, service, workflow), queryFn: () => workflowsApi.hook(service, workflow), enabled, retry: false, ...live });
/** A whole result, for one that was too large to come along. */
export const useStep = (projectId: string, run: string, position: number, enabled: boolean) =>
  useQuery({ queryKey: wk.step(projectId, run, position), queryFn: () => workflowsApi.step(projectId, run, position), enabled, retry: false, ...live });

type Pages = InfiniteData<WorkflowRunPage, string | undefined>;

/** What a list has of a run that is not loaded yet. */
export const knownRun = (projectId: string, run: string) =>
  queryClient.getQueriesData<Pages>({ queryKey: wk.lists(projectId) }).flatMap(([, d]) => d?.pages.flatMap((p) => p.items) ?? []).find((r) => r.id === run);

export const readAgain = (projectId: string) => queryClient.invalidateQueries({ queryKey: wk.all(projectId) });

/** A run the server just answered with: shown now, in the lists as well. */
export function take(projectId: string, r: WorkflowRunView) {
  queryClient.setQueryData(wk.one(projectId, r.id), r);
  queryClient.setQueriesData<Pages>({ queryKey: wk.lists(projectId) }, (d) => d && { ...d, pages: d.pages.map((p) => ({ ...p, items: p.items.map((i) => (i.id === r.id ? rowOf(r) : i)) })) });
}
/** A row is a run without what only its own page shows. */
const rowOf = ({ timeline: _t, input: _i, result: _r, ...row }: WorkflowRunView): WorkflowRun => row;

/** Queries that are asked once more when their answer is there. */
const behind = new WeakSet<Query>();
/**
 * Reads one again after an event, and never in place of a request that is under way: when events come faster than
 * answers, none would ever arrive. What came meanwhile is read after it, by `then`.
 */
function readOn(q: Query, then: () => void) {
  // One that failed with nothing to show keeps its error and its Retry, or it would flicker between that and loading.
  if (q.state.status === "error" && q.state.data === undefined) return;
  const busy = q.isActive() && q.state.fetchStatus === "fetching";
  if (busy && behind.has(q)) return;
  if (busy) behind.add(q);
  void queryClient.invalidateQueries({ queryKey: q.queryKey, exact: true }, { cancelRefetch: false }).finally(() => {
    if (busy && behind.delete(q)) then();
  });
}

/** Events that were taken: a page and a panel may both listen, and once is enough. */
const taken = new WeakSet<object>();
/** Lists that are read again soon. */
const soon = new Map<string, ReturnType<typeof setTimeout>>();

function listsSoon(projectId: string) {
  if (soon.has(projectId)) return;
  soon.set(
    projectId,
    setTimeout(() => {
      soon.delete(projectId);
      for (const queryKey of [wk.overview(projectId), wk.lists(projectId), ["workflows", projectId, "line"], ["workflows", projectId, "hook"]]) queryClient.getQueryCache().findAll({ queryKey }).forEach((q) => readOn(q, () => listsSoon(projectId)));
    }, getSetting("ui.workflows.refresh_interval")),
  );
}

export function useWorkflowsLive(projectId: string) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") void readAgain(projectId);
    was.current = status;
  }, [status, projectId]);
  useTopic(`project.${projectId}.workflows`, (ev) => {
    if (ev.kind !== "workflows.changed" || ev.payload.case !== "json" || taken.has(ev)) return;
    taken.add(ev);
    const { ids } = parseJsonBytes<{ ids?: string[] }>(ev.payload.value);
    // No ids: too many to name.
    const named = ({ queryKey: k }: Query) => (k[2] === "one" || k[2] === "step") && k[4] !== "input" && (!ids?.length || ids.includes(k[3] as string));
    const read = (q: Query) => readOn(q, () => read(q));
    queryClient.getQueryCache().findAll({ queryKey: wk.all(projectId), predicate: named }).forEach(read);
    listsSoon(projectId);
  });
}
