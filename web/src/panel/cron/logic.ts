// Pure cron-tab logic: merging live cron.run events into the history, run
// status presentation and the "in 5m" / "in 2h 10m" countdown text.
import type { CronRun, CronRunStatus, CronView } from "@/panel/runtime/api";
import type { StateTone } from "@/ui/status";

/**
 * Puts one run into the view by id: a start event adds a running row, the end
 * event for the same id replaces it in place. Newest first by scheduled time,
 * capped at `max` (finished runs fall off the end, running ones never do).
 */
export function mergeRun(view: CronView, run: CronRun, max = 50): CronView {
  const i = view.runs.findIndex((r) => r.id === run.id);
  // An older event (a start arriving after its end) never overwrites a finished run.
  if (i >= 0 && run.status === "running" && view.runs[i]!.status !== "running") return view;
  const runs = i >= 0 ? view.runs.map((r, k) => (k === i ? { ...r, ...run } : r)) : [run, ...view.runs];
  runs.sort((a, b) => Date.parse(b.startedAt ?? b.scheduledAt) - Date.parse(a.startedAt ?? a.scheduledAt));
  const keep = runs.filter((r, k) => k < max || r.status === "running");
  return { ...view, runs: keep };
}

/** A scheduled firing passed: drop it from nextRuns (the server's list refreshes on the next fetch). */
export function dropPast(nextRuns: string[], now: number): string[] {
  return nextRuns.filter((t) => Date.parse(t) > now);
}

/** Countdown to a firing: "now", "in 45s", "in 5m", "in 2h 10m", "in 3d". */
export function until(ms: number): string {
  if (ms < 1000) return "now";
  const s = Math.round(ms / 1000);
  if (s < 60) return `in ${s}s`;
  const m = Math.round(ms / 60_000);
  if (m < 60) return `in ${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `in ${h}h${m % 60 ? ` ${m % 60}m` : ""}`;
  return `in ${Math.round(h / 24)}d`;
}

export const statusLabel: Record<CronRunStatus, string> = {
  running: "Running",
  succeeded: "Succeeded",
  failed: "Failed",
  timed_out: "Timed out",
  skipped: "Skipped",
  missed: "Missed",
};

export const statusTone: Record<CronRunStatus, StateTone> = {
  running: "building",
  succeeded: "live",
  failed: "crashed",
  timed_out: "crashed",
  skipped: "old",
  missed: "restarting",
};

/** What a finished run took, from durationMs or its timestamps. */
export function runDuration(r: CronRun, now = Date.now()): number | undefined {
  if (r.durationMs) return r.durationMs;
  if (!r.startedAt) return undefined;
  return (r.finishedAt ? Date.parse(r.finishedAt) : now) - Date.parse(r.startedAt);
}

/** The one-line explanation under a run: the server's message, else its last output line, else a sentence per status. */
export function runSummary(r: CronRun): string {
  if (r.message) return r.message;
  const last = r.output?.findLast((l) => l.trim());
  if (last) return last;
  switch (r.status) {
    case "succeeded":
      return "Exited with code 0";
    case "failed":
      return r.exitCode != null ? `Exited with code ${r.exitCode}` : "Failed";
    case "timed_out":
      return "Stopped: it ran longer than the timeout (Settings › Schedule)";
    case "skipped":
      return "Skipped: the previous run was still going (overlap: skip)";
    case "missed":
      return "Missed: the server was down or busy at the scheduled time";
    default:
      return "Running";
  }
}

export const isRunning = (r: CronRun) => r.status === "running";
