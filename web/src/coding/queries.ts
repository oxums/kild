// Query cache and live updates of the coding view: one list request per
// environment and one per opened task, then coding.task.* events on env.<id>
// keep them current (a reconnect refetches what the socket missed).
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { getSetting } from "@/settings/store";
import { codingApi, type AccessAsk, type CodingTask, type CodingTaskView, type LoopEvent, type QueuedMessage } from "./api";
import { appendEvent, busy } from "./logic";

export const qks = {
  list: (envId: string) => ["coding-tasks", envId] as const,
  task: (id: string) => ["coding-task", id] as const,
};

/** When each task last changed, as far as an event or an answer said. */
const latest = new Map<string, number>();
const older = (a: CodingTask, than: number | undefined) => than !== undefined && Date.parse(a.updatedAt) < than;

/** One task with its transcript. An answer that an event overtook on its way is asked for again. */
async function loadTask(id: string): Promise<CodingTaskView> {
  const v = await codingApi.get(id);
  return older(v.task, latest.get(id)) ? codingApi.get(id) : v;
}

export const useCodingTasks = (envId: string) => useQuery({ queryKey: qks.list(envId), queryFn: () => codingApi.list(envId), staleTime: Infinity });
export const useCodingTask = (id: string | undefined) =>
  useQuery({ queryKey: qks.task(id ?? ""), queryFn: () => loadTask(id!), enabled: !!id, staleTime: Infinity });

/** Takes in what the server said, unless something newer is here: an answer and its event may cross. */
export function putTask(t: CodingTask) {
  const at = Date.parse(t.updatedAt);
  if (!older(t, latest.get(t.id)) && at) latest.set(t.id, at);
  queryClient.setQueryData<CodingTask[]>(qks.list(t.environmentId), (l) => {
    const was = l?.find((x) => x.id === t.id);
    if (!l || (was && older(t, Date.parse(was.updatedAt)))) return l;
    return was ? l.map((x) => (x === was ? t : x)) : [t, ...l];
  });
  queryClient.setQueryData<CodingTaskView>(qks.task(t.id), (v) => (v && !older(t, Date.parse(v.task.updatedAt)) ? { ...v, task: t } : v));
}

/** Takes in the hosts that a task asked for, all of them. */
export const putAsks = (id: string, items: AccessAsk[]) =>
  queryClient.setQueryData<CodingTaskView>(qks.task(id), (v) => (v ? { ...v, access: { ...v.access, items } } : v));

/** Reads a task again after the server said the one on screen is out of date. */
export async function reloadTask(id: string): Promise<CodingTask> {
  const v = await loadTask(id);
  queryClient.setQueryData(qks.task(id), v);
  putTask(v.task);
  return v.task;
}

export function dropTask(envId: string, id: string) {
  queryClient.setQueryData<CodingTask[]>(qks.list(envId), (l) => l?.filter((x) => x.id !== id));
  queryClient.removeQueries({ queryKey: qks.task(id) });
  latest.delete(id);
}

/** Who follows each environment now, and the events already applied: the page and a TaskTranscript in it both follow, and streamed text must join once. */
const followers = new Map<string, number>();
const applied = new WeakSet<object>();

export function useCodingLive(envId: string) {
  useEffect(() => {
    followers.set(envId, (followers.get(envId) ?? 0) + 1);
    return () => {
      const left = followers.get(envId)! - 1;
      followers.set(envId, left);
      if (left) return;
      // Nobody hears its events now: whoever opens these again reads them again.
      void queryClient.invalidateQueries({ queryKey: qks.list(envId), refetchType: "none" });
      void queryClient.invalidateQueries({ queryKey: ["coding-task"], refetchType: "none" });
    };
  }, [envId]);
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") {
      void queryClient.invalidateQueries({ queryKey: qks.list(envId) });
      void queryClient.invalidateQueries({ queryKey: ["coding-task"] });
    }
    was.current = status;
  }, [status, envId]);
  useTopic(`env.${envId}`, (ev) => {
    if (applied.has(ev)) return;
    applied.add(ev);
    switch (ev.kind) {
      case "coding.task.deleted":
        return dropTask(envId, ev.id);
      case "coding.task.updated":
        if (ev.payload.case === "json") {
          const t = parseJsonBytes<CodingTask>(ev.payload.value);
          putTask(t);
          // The agent stopped writing: read the transcript once more, whole, in case a piece was missed live.
          if (!busy(t.state)) void queryClient.invalidateQueries({ queryKey: qks.task(t.id) });
        }
        return;
      case "coding.task.event":
        if (ev.payload.case === "json") {
          const e = parseJsonBytes<LoopEvent>(ev.payload.value);
          queryClient.setQueryData<CodingTaskView>(qks.task(ev.id), (v) => (v ? { ...v, events: appendEvent(v.events ?? [], e, getSetting("ui.coding.transcript_rows")) } : v));
        }
        return;
      case "coding.task.queue":
        if (ev.payload.case === "json") {
          const { queue } = parseJsonBytes<{ queue: QueuedMessage[] }>(ev.payload.value);
          queryClient.setQueryData<CodingTaskView>(qks.task(ev.id), (v) => (v ? { ...v, queue } : v));
        }
        return;
      case "coding.access.asked":
      case "coding.access.answered":
        if (ev.payload.case === "json") putAsks(ev.id, parseJsonBytes<{ access: AccessAsk[] }>(ev.payload.value).access);
    }
  });
}
