// Pure cron-monitor helpers shared by the monitor editor and monitors/logic.
import type { MonitorInput } from "@/monitors/types";
import type { CronRunProblem } from "./api";

export const PROBLEMS: CronRunProblem[] = [
  "missed",
  "late",
  "failed",
  "overrun",
  "unusual",
];

/** Client-side checks for a cron draft (the server checks again, with fixes). */
export function cronErrors(d: MonitorInput): {
  cron?: string;
  serviceId?: string;
} {
  const c = d.cron;
  if (!c) return { cron: "Set the job's schedule" };
  if (c.source === "service")
    return d.serviceId ? {} : { serviceId: "Pick the cron service to watch" };
  if (!c.schedule?.trim() && !c.periodSeconds)
    return {
      cron: "Set a schedule (0 3 * * *) or how often it runs (every 1h)",
    };
  if (
    c.periodSeconds !== undefined &&
    (Number.isNaN(c.periodSeconds) || c.periodSeconds < 60)
  )
    return { cron: "Every 1m or more, like 15m or 1h" };
  return {};
}
