// ?mock=1: right-sizing for the demo environments. Values are ones the fields
// accept, as the server's are; stage and dismiss only mark the list.
import type { InsightSuggestion, SuggestionList } from "./api";

const MiB = 1 << 20;
const DAY = 86_400_000;

export function mockInsight() {
  const chart = (peak: number) => Array.from({ length: 60 }, (_, i) => ({ t: Date.now() - (60 - i) * DAY * (7 / 60), v: peak * (0.55 + 0.2 * Math.sin(i / 4) + (i % 24 === 9 ? 0.25 : 0)) }));
  const sg = (env: string, res: string, name: string, kind: string, dimension: "memory" | "cpu", current: number, suggested: number, peak: number, p: Partial<InsightSuggestion> = {}): InsightSuggestion => {
    const text = (v: number) => (dimension === "cpu" ? `${v} vCPU` : `${v / MiB} MiB`);
    return {
      id: `${env}~${res}~${dimension}`, environmentId: env, resourceId: res, name, kind, dimension, direction: suggested < current ? "lower" : "raise", current, suggested,
      config: dimension === "cpu" ? "cpuLimit" : "memoryLimit", confidence: "high",
      summary: `${name}: ${dimension === "cpu" ? "CPU" : "memory"} limit ${text(current)} to ${text(suggested)}, peak ${text(peak)} in 7 days`,
      why: [`Peak ${text(peak)} over the window, plus 15% margin, rounded up to ${dimension === "cpu" ? "0.25 vCPU" : "128 MiB"}: never under the peak.`],
      evidence: { peak, percentile: peak * 0.9, pctOf: dimension === "cpu" ? 95 : 99, coverage: 1, days: 7, chart: chart(peak) }, ...p,
    };
  };
  const all = [
    sg("env_prod", "res_web", "Web app", "service", "cpu", 2, 0.25, 0.12),
    sg("env_prod", "res_web", "Web app", "service", "memory", 1024 * MiB, 384 * MiB, 310 * MiB),
    sg("env_prod", "res_redis", "Redis", "database", "memory", 512 * MiB, 256 * MiB, 190 * MiB, { warnings: ["Databases use spare memory as a cache: a lower limit can make queries slower even with no out-of-memory kill. Watch query times after the change."] }),
    sg("env_staging", "res_worker", "Worker", "service", "memory", 512 * MiB, 640 * MiB, 512 * MiB, { oom: true }),
  ];
  const gone = new Map<string, number>();
  const list = async (envId: string): Promise<SuggestionList> => {
    const mine = all.filter((s) => s.environmentId === envId);
    return {
      environmentId: envId, computedAt: Date.now() - 600_000, windowMs: 7 * DAY, notes: [], dismissDays: 30,
      suggestions: mine.filter((s) => !gone.has(s.id)),
      dismissed: mine.filter((s) => gone.has(s.id)).map((suggestion) => ({ suggestion, dismissal: { at: gone.get(suggestion.id)! } })),
    };
  };
  return { list, dismiss: async (id: string) => (gone.set(id, Date.now()), { at: Date.now() }), undismiss: async (id: string) => void gone.delete(id) };
}
