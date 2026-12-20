// A service's counting filters live in its config (config.analytics): read
// the staged copy first, and stage edits like every other setting.
import type { Resource } from "@/api/types";
import { stage } from "@/panel/ops";
import type { AnalyticsConfig, AnalyticsView } from "./api";

/** The service's own filters (staged edits included), else what the server applies. */
export function configOf(r: Resource, v?: AnalyticsView): AnalyticsConfig {
  const own = r.config?.analytics;
  return own && typeof own === "object" ? (own as AnalyticsConfig) : (v?.config ?? {});
}

/** Stages a change to config.analytics. */
export function stageFilters(envId: string, r: Resource, next: AnalyticsConfig, what = "analytics filters") {
  return stage(envId, r.id, { config: { ...r.config, analytics: next } }, what);
}
