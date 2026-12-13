// Live events → monitor and dashboard caches. Topic project.<id>; kinds
// (core/monitors):
//   monitor.created / monitor.updated  Monitor          → the list
//   monitor.deleted                    {id}             → gone
//   monitor.state                      {id, state}      → the list, history, alerts
//   dashboard.created / .updated       Dashboard        → list and the open one
//   dashboard.deleted                  {id}             → gone
// After a reconnect that couldn't replay, the caches are refetched.
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { dk, dropDashboard, putDashboard } from "@/dashboards/queries";
import type { Dashboard } from "@/dashboards/types";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { dropMonitor, mk, putMonitor, putState } from "./queries";
import type { AlertState, Monitor } from "./types";

const json = <T>(ev: Event): T | undefined => (ev.payload.case === "json" ? parseJsonBytes<T>(ev.payload.value) : undefined);

/** Applies one event; returns whether it was ours. */
export function applyObsEvent(qc: QueryClient, projectId: string, ev: Event): boolean {
  switch (ev.kind) {
    case "monitor.created":
    case "monitor.updated": {
      const m = json<Monitor>(ev);
      if (m) putMonitor(qc, m);
      return true;
    }
    case "monitor.deleted":
      dropMonitor(qc, projectId, ev.id);
      return true;
    case "monitor.state": {
      const s = json<{ id: string; state: AlertState }>(ev);
      if (s?.state) putState(qc, projectId, s.id || ev.id, s.state);
      return true;
    }
    case "dashboard.created":
    case "dashboard.updated": {
      const d = json<Dashboard>(ev);
      if (d) putDashboard(qc, { ...d, panels: d.panels ?? [] });
      return true;
    }
    case "dashboard.deleted":
      dropDashboard(qc, projectId, ev.id);
      return true;
  }
  return false;
}

/** Keeps the project's monitors, alerts and dashboards live while mounted. */
export function useObsLive(projectId: string) {
  const qc = useQueryClient();
  useTopic(`project.${projectId}`, (ev) => void applyObsEvent(qc, projectId, ev));
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (was.current !== "open" && status === "open" && was.current !== "connecting") {
      void qc.invalidateQueries({ queryKey: mk.all });
      void qc.invalidateQueries({ queryKey: dk.all });
    }
    was.current = status;
  }, [status, qc]);
}
