// Cron monitoring (core/api/ops_cronmon.go): a monitor's status, runs with
// their problems and ping URL; the cron monitors watching one service.
import * as sdk from "@/gen/api/sdk.gen";
import type { CronMonitorView } from "@/gen/api/types.gen";
import { bootMode } from "@/app/boot";
import { arr, o } from "@/traces/http";

export type { CronMonitorView };
export type CronRunProblem =
  "missed" | "late" | "failed" | "overrun" | "unusual";

export const cronmonApi = {
  get: async (projectId: string, monitorId: string) =>
    (await sdk.getCronMonitor({ ...o, path: { id: projectId, monitorId } }))
      .data,
  // shortcut: the mock backend (?mock=1) has no cron monitoring yet; it shows "Not monitored". Add one to src/monitors/mock.ts when demos need it.
  forResource: async (resourceId: string) =>
    bootMode() === "mock"
      ? []
      : arr(
          (
            await sdk.listResourceCronMonitors({
              ...o,
              path: { id: resourceId },
            })
          ).data.items,
        ),
  rotate: async (projectId: string, monitorId: string) =>
    (await sdk.rotateCronPingUrl({ ...o, path: { id: projectId, monitorId } }))
      .data,
};

/** The full ping URL: the server sends a path; this browser reaches the server at its own origin. */
export const pingUrlOf = (v: Pick<CronMonitorView, "pingUrl">) =>
  v.pingUrl ? new URL(v.pingUrl, window.location.origin).toString() : "";

export const PROBLEM_LABEL: Record<CronRunProblem, string> = {
  missed: "Missed",
  late: "Late",
  failed: "Failed",
  overrun: "Ran too long",
  unusual: "Unusually long",
};
export const PROBLEM_HINT: Record<CronRunProblem, string> = {
  missed: "No run started inside the grace time after it was due",
  late: "Started after its time plus the grace time",
  failed: "Exited with a non-zero status or pinged /fail",
  overrun: "Ran longer than its max runtime (or its run timeout)",
  unusual: "Took much longer than recent runs usually do",
};
