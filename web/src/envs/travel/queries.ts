// Time travel, live: timetravel.* events carry the whole point or run and go
// straight into the caches, never an older one over a newer one. What they
// change elsewhere (the disk used, the next scheduled one, a plan somebody
// reads) is read again (tkdodo.eu/blog/using-web-sockets-with-react-query).
import { keepPreviousData, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { qk, useProjects } from "@/api/queries";
import { useNow } from "@/backups/parts";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { serverNow } from "@/live/client";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";
import { travelApi, type Ask, type Point, type Run, type RunView, type State } from "./api";
import { openRun } from "./logic";

export const tk = {
  state: (envId: string) => ["time-travel", envId] as const,
  runs: (envId: string) => ["time-travel-runs", envId] as const,
  run: (id: string) => ["time-travel-run", id] as const,
  plans: (envId: string) => ["time-travel-plan", envId] as const,
  deployed: (envId: string) => ["time-travel-deployed", envId] as const,
};

const newer = (a: Run | undefined, b: Run) => !a || Date.parse(b.updatedAt) >= Date.parse(a.updatedAt);
const inList = (list: Run[], r: Run) => (list.some((x) => x.id === r.id) ? list.map((x) => (x.id === r.id && newer(x, r) ? r : x)) : [r, ...list].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt)));

/** Puts a run where it is shown: from an event, or from the answer of a click. */
export function putRun(qc: QueryClient, r: Run) {
  const before = qc.getQueryData<Run[]>(tk.runs(r.environmentId))?.find((x) => x.id === r.id)?.state;
  qc.setQueryData<Run[]>(tk.runs(r.environmentId), (l) => l && inList(l, r));
  qc.setQueryData<State>(tk.state(r.environmentId), (s) => s && { ...s, runs: inList(s.runs, r) });
  qc.setQueryData<RunView>(tk.run(r.id), (v) => (v && newer(v.run, r) ? { ...v, run: r } : v));
  if (before === r.state || openRun(r)) return;
  for (const queryKey of [tk.run(r.id), tk.state(r.environmentId), qk.env(r.environmentId)]) void qc.invalidateQueries({ queryKey });
  if (r.mode === "copy") void qc.invalidateQueries({ queryKey: qk.projects });
}

/** Puts a point where it is shown, in its place in time. */
export function putPoint(qc: QueryClient, p: Point) {
  qc.setQueryData<State>(tk.state(p.environmentId), (s) => s && { ...s, points: [p, ...s.points.filter((x) => x.id !== p.id)].sort((a, b) => Date.parse(b.at) - Date.parse(a.at) || b.seq - a.seq) });
}

export function dropPoint(qc: QueryClient, envId: string, id: string) {
  qc.setQueryData<State>(tk.state(envId), (s) => s && { ...s, points: s.points.filter((x) => x.id !== id) });
}

const SETTLED = new Set(["active", "removed", "failed", "crashed", "paused"]);

export function applyTravelEvent(qc: QueryClient, envId: string, ev: Event) {
  const body = <T>() => (ev.payload.case === "json" ? parseJsonBytes<T>(ev.payload.value) : undefined);
  const again = (key: readonly unknown[]) => void qc.invalidateQueries({ queryKey: key });
  switch (ev.kind) {
    case "timetravel.point": {
      const p = body<Point>();
      if (!p) return;
      putPoint(qc, p);
      if (p.state === "taking") return;
      again(tk.state(envId));
      break;
    }
    case "timetravel.point.deleted":
      dropPoint(qc, envId, ev.id);
      again(tk.state(envId));
      break;
    case "timetravel.run": {
      const r = body<Run>();
      if (r) putRun(qc, r);
      return;
    }
    case "deployment.created":
    case "deployment.updated":
      if (!SETTLED.has(body<{ state?: string }>()?.state ?? "")) return;
      again(tk.deployed(envId));
      break;
    case "revision.created":
      break;
    default:
      return;
  }
  again(tk.plans(envId)); // what somebody is looking at is not what it says any more
  // And an undo would take back more. A run that goes on has none yet.
  void qc.invalidateQueries({
    queryKey: ["time-travel-run"],
    predicate: (q) => {
      const r = (q.state.data as RunView | undefined)?.run;
      return r?.environmentId === envId && !openRun(r);
    },
  });
}

/** Keeps an environment's time travel live while mounted (../life/LifeHost.tsx). */
export function useTravelLive(envId: string | null | undefined) {
  const qc = useQueryClient();
  useTopic(envId && `env.${envId}`, (ev) => envId && applyTravelEvent(qc, envId, ev));
}

/** Now by the server's clock: "an hour ago" and the time an undo has left are of its moments, however wrong this browser's clock is. */
export const useServerTime = (ms?: number) => useNow(ms, serverNow);

/** How often to ask while the live connection is away. */
function usePoll(on = true): number | false {
  const offline = useLiveStatus() !== "open";
  const every = useSetting("ui.backups.poll_interval");
  return offline && on ? every : false;
}

export const useTravel = (envId: string, enabled = true) => useQuery({ queryKey: tk.state(envId), queryFn: () => travelApi.state(envId), enabled, staleTime: 30_000, refetchInterval: usePoll(enabled) });
export const useRuns = (envId: string, enabled = true) => useQuery({ queryKey: tk.runs(envId), queryFn: () => travelApi.runs(envId), enabled, staleTime: 60_000, refetchInterval: usePoll(enabled) });
export const useRun = (id: string | undefined) => useQuery({ queryKey: tk.run(id ?? ""), queryFn: () => travelApi.run(id!), enabled: !!id, refetchInterval: usePoll(!!id), meta: { asks: true } });
export const useDeployed = (envId: string, enabled = true) => useQuery({ queryKey: tk.deployed(envId), queryFn: () => travelApi.deployed(envId), enabled, staleTime: 60_000 });

/** Copies that were seen to be gone. They stay so while the environments are read again. */
const gone = new Set<string>();
/** Whether the copy a run made was deleted since. One that is missing while the environments are read may be a new one. */
export function useDeleted(): (r: Run) => boolean {
  const q = useProjects();
  return (r) => {
    if (r.mode !== "copy" || r.state !== "done") return false;
    const id = r.intoEnvironmentId;
    if (q.data?.environments.some((e) => e.id === id)) gone.delete(id);
    else if (q.isSuccess && q.fetchStatus === "idle" && q.errorUpdatedAt <= q.dataUpdatedAt) gone.add(id); // a list that could not be read again says nothing
    return gone.has(id);
  };
}

/** What going back would do. The one before stays in view until this one is there. */
export const usePlan = (envId: string, ask: Ask | null) =>
  useQuery({ queryKey: [...tk.plans(envId), ask], queryFn: ({ signal }) => travelApi.plan(envId, ask!, signal), enabled: !!ask, staleTime: 15_000, placeholderData: keepPreviousData, retry: false, meta: { asks: true } }); // nobody goes back by a plan that could not be made again
