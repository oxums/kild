// Query cache and live updates of the coding view: one list request per
// environment and one per opened task, then coding.task.* events on env.<id>
// keep them current (a reconnect refetches what the socket missed).
import { useQuery } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { queryClient } from "@/app/queryClient";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { parseJsonBytes } from "@/live/frames";
import { getSetting } from "@/settings/store";
import { codingApi, type CodingTask, type CodingTaskView, type LoopEvent } from "./api";
import { appendEvent } from "./logic";

export const qks = {
  list: (envId: string) => ["coding-tasks", envId] as const,
  task: (id: string) => ["coding-task", id] as const,
};

export const useCodingTasks = (envId: string) => useQuery({ queryKey: qks.list(envId), queryFn: () => codingApi.list(envId), staleTime: Infinity });
export const useCodingTask = (id: string | undefined) =>
  useQuery({ queryKey: qks.task(id ?? ""), queryFn: () => codingApi.get(id!), enabled: !!id, staleTime: Infinity });

export function putTask(t: CodingTask) {
  queryClient.setQueryData<CodingTask[]>(qks.list(t.environmentId), (l) => (l ? (l.some((x) => x.id === t.id) ? l.map((x) => (x.id === t.id ? t : x)) : [t, ...l]) : l));
  queryClient.setQueryData<CodingTaskView>(qks.task(t.id), (v) => (v ? { ...v, task: t } : v));
}

export function dropTask(envId: string, id: string) {
  queryClient.setQueryData<CodingTask[]>(qks.list(envId), (l) => l?.filter((x) => x.id !== id));
  queryClient.removeQueries({ queryKey: qks.task(id) });
}

export function useCodingLive(envId: string) {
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
    switch (ev.kind) {
      case "coding.task.deleted":
        return dropTask(envId, ev.id);
      case "coding.task.updated":
        if (ev.payload.case === "json") putTask(parseJsonBytes<CodingTask>(ev.payload.value));
        return;
      case "coding.task.event":
        if (ev.payload.case === "json") {
          const e = parseJsonBytes<LoopEvent>(ev.payload.value);
          queryClient.setQueryData<CodingTaskView>(qks.task(ev.id), (v) => (v ? { ...v, events: appendEvent(v.events ?? [], e, getSetting("ui.coding.transcript_rows")) } : v));
        }
    }
  });
}
