// The cron view's cache and its live updates: cron.run events on env.<id>
// (one when a run starts, one when it ends, same id) merge into the history in
// place, so the list never refetches per event.
import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { runtime, type CronRun, type CronView } from "@/panel/runtime/api";
import { mergeRun } from "./logic";

export const cronKey = (resourceId: string) => ["cron", resourceId] as const;

export function useCron(resourceId: string, enabled = true) {
  return useQuery({ queryKey: cronKey(resourceId), queryFn: () => runtime.cron(resourceId), enabled });
}

/** Applies one cron.run event. Returns whether it was one. */
export function applyCronEvent(qc: QueryClient, ev: Event): boolean {
  if (ev.kind !== "cron.run" || ev.payload.case !== "json") return false;
  const run = parseJsonBytes<CronRun>(ev.payload.value);
  qc.setQueryData<CronView>(cronKey(run.resourceId), (v) => v && mergeRun(v, run));
  // A scheduled firing started: the next-runs list moved on; refresh it quietly.
  if (run.status === "running" && run.trigger === "schedule") void qc.invalidateQueries({ queryKey: cronKey(run.resourceId) });
  return true;
}

/** Keeps the cron views of an environment live while mounted; catches up after a reconnect. */
export function useCronLive(envId: string, resourceId: string) {
  const qc = useQueryClient();
  useTopic(envId ? `env.${envId}` : null, (ev) => void applyCronEvent(qc, ev));
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    // Events missed while the socket was down: one refetch when it is back.
    if (status === "open" && was.current !== "open") void qc.invalidateQueries({ queryKey: cronKey(resourceId) });
    was.current = status;
  }, [qc, status, resourceId]);
}
