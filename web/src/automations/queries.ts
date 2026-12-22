// Query cache and live updates of the automations page: one list, its options,
// and the runs of the opened automation. automation.* events on
// project.<id>.automations keep them current; a reconnect or a new visit reads
// again what nobody heard.
import { useInfiniteQuery, useQuery, type InfiniteData } from "@tanstack/react-query";
import { useEffect, useMemo, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { patched } from "./logic";
import { useChanges } from "./store";
import { automationsApi, type Automation, type AutomationOptions, type AutomationRun, type AutomationRunList } from "./api";

export const ak = {
  /** Everything of a project: its list and options. */
  all: (projectId: string) => ["automations", projectId] as const,
  list: (projectId: string) => ["automations", projectId, "list"] as const,
  options: (projectId: string, envId?: string) => ["automations", projectId, "options", envId ?? ""] as const,
  runs: (id: string) => ["automation-runs", id] as const,
  run: (id: string) => ["automation-run", id] as const,
};

const live = { staleTime: Infinity, refetchOnMount: "always" } as const;

export const useAutomations = (projectId: string) => useQuery({ queryKey: ak.list(projectId), queryFn: () => automationsApi.list(projectId), ...live });
/** The list with this person's changes that are still on their way. The cache itself holds only what the server said. */
export function useShown(list: Automation[] | undefined) {
  const on = useChanges();
  return useMemo(() => (on.length ? list?.map((a) => on.reduce((x, c) => (c.id === a.id ? patched(x, c.p) : x), a)) : list), [list, on]);
}
/** What is missing depends on settings and providers, which send no event here: read again on every visit and when the window comes back. */
export const useOptions = (projectId: string, envId?: string) =>
  useQuery({
    queryKey: ak.options(projectId, envId),
    queryFn: () => automationsApi.options(projectId, envId),
    refetchOnWindowFocus: true,
    // Another environment of the same project keeps what is shown until its own answer comes.
    placeholderData: (before: AutomationOptions | undefined, q) => (q?.queryKey[1] === projectId ? before : undefined),
  });
export const useRuns = (id: string) =>
  useInfiniteQuery({
    queryKey: ak.runs(id),
    queryFn: ({ pageParam }) => automationsApi.runs(id, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (p) => p.next,
    ...live,
  });
export const useRun = (id: string | undefined) => useQuery({ queryKey: ak.run(id ?? ""), queryFn: () => automationsApi.getRun(id!), enabled: !!id, ...live });

export const cached = (projectId: string) => queryClient.getQueryData<Automation[]>(ak.list(projectId));

const setAutomation = (a: Automation) =>
  queryClient.setQueryData<Automation[]>(ak.list(a.projectId), (l) => l?.map((x) => (x.id === a.id ? a : x)));

/** Takes in what the server said, unless something newer is here: an answer and its event may cross. */
export function putAutomation(a: Automation) {
  queryClient.setQueryData<Automation[]>(ak.list(a.projectId), (l) => {
    const was = l?.find((x) => x.id === a.id);
    if (!l || (was && Date.parse(was.updatedAt) > Date.parse(a.updatedAt))) return l;
    return was ? l.map((x) => (x === was ? a : x)) : [...l, a];
  });
}

export function dropAutomation(projectId: string, id: string) {
  queryClient.setQueryData<Automation[]>(ak.list(projectId), (l) => l?.filter((x) => x.id !== id));
  queryClient.removeQueries({ queryKey: ak.runs(id) });
}

export function putRun(r: AutomationRun) {
  queryClient.setQueryData(ak.run(r.id), r);
  queryClient.setQueryData<InfiniteData<AutomationRunList, string | undefined>>(ak.runs(r.automationId), (d) => {
    const first = d?.pages[0];
    if (!d || !first) return d;
    if (!d.pages.some((p) => p.items.some((x) => x.id === r.id))) return { ...d, pages: [{ ...first, items: [r, ...first.items] }, ...d.pages.slice(1)] };
    return { ...d, pages: d.pages.map((p) => ({ ...p, items: p.items.map((x) => (x.id === r.id ? r : x)) })) };
  });
}

/** The answer of Run now. Its events may be here already, and they are newer. */
export function startedRun(r: AutomationRun) {
  if (!queryClient.getQueryData(ak.run(r.id))) putRun(r);
  const a = cached(r.projectId)?.find((x) => x.id === r.automationId);
  if (a && !a.recent.some((d) => d.id === r.id)) setAutomation({ ...a, recent: [...a.recent, { id: r.id, state: r.state, at: r.createdAt }] });
}

export function useAutomationsLive(projectId: string) {
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting")
      for (const queryKey of [ak.all(projectId), ["automation-runs"], ["automation-run"]]) void queryClient.invalidateQueries({ queryKey });
    was.current = status;
  }, [status, projectId]);
  useTopic(`project.${projectId}.automations`, (ev) => {
    if (ev.kind === "automation.deleted") return dropAutomation(projectId, ev.id);
    if (ev.payload.case !== "json") return;
    if (ev.kind === "automation.updated") putAutomation(parseJsonBytes<Automation>(ev.payload.value));
    else if (ev.kind === "automation.run.updated") putRun(parseJsonBytes<AutomationRun>(ev.payload.value));
  });
}
