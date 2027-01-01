// Router analytics REST seam (core/api/ops_analytics.go, D202, D38). Same
// transport as envs: session cookie, problems as ApiError with the server's
// what / why / fix. Live: analytics.updated and analytics.recount on env.<id>
// (event id: the service id), so the tab refetches only for its own service.
// Mock (?mock=1): src/mock/analytics.ts, loaded on first use.
import { useQueryClient } from "@tanstack/react-query";
import { bootMode } from "@/app/boot";
import { enc, get, send } from "@/envs/api";
import type {
  AnalyticsConfig,
  AnalyticsCount,
  AnalyticsPreset,
  AnalyticsPresetRef,
  AnalyticsPresetUpdate,
  AnalyticsPreview,
  AnalyticsRecountState,
  AnalyticsRule,
  AnalyticsTestResult,
  AnalyticsTotals,
  AnalyticsView,
} from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";

export type {
  AnalyticsConfig,
  AnalyticsCount,
  AnalyticsPreset,
  AnalyticsPresetRef,
  AnalyticsPresetUpdate,
  AnalyticsPreview,
  AnalyticsRecountState,
  AnalyticsRule,
  AnalyticsTestResult,
  AnalyticsTotals,
  AnalyticsView,
};
export type RuleKind = AnalyticsRule["kind"];
export type AnalyticsRange = "24h" | "7d" | "30d" | "90d" | "12m";
export const RANGES: AnalyticsRange[] = ["24h", "7d", "30d", "90d", "12m"];

export interface PresetList {
  presets: AnalyticsPreset[] | null;
  /** analytics.filters.default_presets for the project. */
  defaults: string[] | null;
  /** The caller's address as Kild sees it ("Exclude my visits"). */
  yourAddress?: string;
}

export const analyticsKey = {
  view: (serviceId: string, range: AnalyticsRange) => ["analytics", "view", serviceId, range] as const,
  service: (serviceId: string) => ["analytics", "view", serviceId] as const,
  presets: (projectId: string) => ["analytics", "presets", projectId] as const,
};

/** Minutes east of UTC, so day steps start at the viewer's midnight. */
const tz = () => -new Date().getTimezoneOffset();

const live = {
  view: (serviceId: string, range: AnalyticsRange) => get<AnalyticsView>(`/v1/services/${enc(serviceId)}/analytics?range=${range}&tz=${tz()}`),
  presets: (projectId: string) => get<PresetList>(`/v1/analytics/presets${projectId ? `?project=${enc(projectId)}` : ""}`),
  test: (serviceId: string, body: { userAgent?: string; address?: string; config?: AnalyticsConfig }) =>
    send<AnalyticsTestResult>("POST", `/v1/services/${enc(serviceId)}/analytics/test`, body),
  preview: (serviceId: string, config: AnalyticsConfig) => send<AnalyticsPreview>("POST", `/v1/services/${enc(serviceId)}/analytics/preview`, { config }),
  recount: (serviceId: string) => send<AnalyticsRecountState>("POST", `/v1/services/${enc(serviceId)}/analytics/recount`, {}),
};
export type AnalyticsApi = typeof live;

let mock: Promise<AnalyticsApi> | null = null;
const backend = (): Promise<AnalyticsApi> => (bootMode() === "mock" ? (mock ??= import("@/mock/analytics").then((m) => m.mockAnalytics())) : Promise.resolve(live));

export const analyticsApi = new Proxy({} as AnalyticsApi, {
  get: (_, k: keyof AnalyticsApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as AnalyticsApi;

/** Refetches the service's analytics when the server flushes its hour or a recount moves. */
export function useAnalyticsLive(envId: string, serviceId: string) {
  const qc = useQueryClient();
  useTopic(`env.${envId}`, (ev) => {
    if ((ev.kind === "analytics.updated" || ev.kind === "analytics.recount") && ev.id === serviceId)
      void qc.invalidateQueries({ queryKey: analyticsKey.service(serviceId) });
  });
}
