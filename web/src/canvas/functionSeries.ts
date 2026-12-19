// A function card's sparklines: requests and invocations per second in place
// of network in and out (the server samples them from its in-memory counts,
// livev1.ResourceMetrics requestsPerSec / invocationsPerSec). RAM and CPU are
// drawn only for functions whose workload reports them (a process runner such
// as f/source); isolate runners (f/deno, f/workerd) have no workload of their
// own, so flat lines are left out.
import { useSyncExternalStore } from "react";
import { metricsStore } from "@/live/stores";
import type { Series } from "./Sparklines";

export const functionSeries: readonly Series[] = [
  { key: "req", color: "ui.color.requests" },
  { key: "inv", color: "ui.color.invocations" },
];

export const functionStatsSeries: readonly Series[] = [...functionSeries, { key: "mem", color: "ui.color.ram" }, { key: "cpu", color: "ui.color.cpu" }];

/** The card's lines for a resource kind; undefined: the service default (net in, net out, RAM, CPU). */
export function cardSeries(kind: string, stats: boolean): readonly Series[] | undefined {
  if (kind !== "function") return undefined;
  return stats ? functionStatsSeries : functionSeries;
}

/** Whether the resource ever reported memory (sticky, from metricsStore). */
export function useReportsStats(id: string): boolean {
  return useSyncExternalStore(
    (f) => metricsStore.subscribe(id, f),
    () => metricsStore.get(id).stats,
  );
}
