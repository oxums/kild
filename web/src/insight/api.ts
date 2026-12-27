// Right-sizing and capacity REST seam (core/api/ops_insight.go, D214). Same
// transport as envs: session cookie, problems as ApiError with the server's
// what / why / fix. Live: insight.updated on env.<id>.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useTopic } from "@/live/LiveProvider";
import { bootMode } from "@/app/boot";
import { enc, get, send } from "@/envs/api";
import type {
  CapacityView,
  DismissedSuggestion,
  FitView,
  ForecastView,
  InsightDim,
  InsightDismissal,
  InsightFit,
  InsightForecast,
  InsightNode,
  InsightNote,
  InsightPoint,
  InsightShare,
  InsightSpec,
  InsightSuggestion,
  StagedSuggestion,
  SuggestionList,
} from "@/gen/api/types.gen";

export type {
  CapacityView,
  DismissedSuggestion,
  FitView,
  ForecastView,
  InsightDim,
  InsightDismissal,
  InsightFit,
  InsightForecast,
  InsightNode,
  InsightNote,
  InsightPoint,
  InsightShare,
  InsightSpec,
  InsightSuggestion,
  StagedSuggestion,
  SuggestionList,
};

export const insightKey = {
  env: (id: string) => ["insight", "env", id] as const,
  capacity: ["insight", "capacity"] as const,
  forecast: ["insight", "forecast"] as const,
};

export interface FitInput {
  resourceId?: string;
  template?: string;
  specs?: InsightSpec[];
  nodeId?: string;
}

let mock: Promise<ReturnType<typeof import("./mock").mockInsight>> | undefined;
/** The in-browser demo's list (?mock=1), or undefined: the rest of right-sizing needs a server and says so. */
const demo = () => (bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockInsight())) : undefined);

export const insightApi = {
  list: async (envId: string, refresh = false) => (await demo())?.list(envId) ?? get<SuggestionList>(`/v1/environments/${enc(envId)}/suggestions${refresh ? "?refresh=true" : ""}`),
  stage: (id: string, value?: number) => send<StagedSuggestion>("POST", `/v1/suggestions/${enc(id)}/stage`, value === undefined ? {} : { value }),
  dismiss: async (id: string, body: { forGood?: boolean; days?: number }) => (await demo())?.dismiss(id) ?? send<InsightDismissal>("POST", `/v1/suggestions/${enc(id)}/dismiss`, body),
  undismiss: async (id: string) => {
    const d = await demo();
    return d ? d.undismiss(id) : send<void>("DELETE", `/v1/suggestions/${enc(id)}/dismiss`);
  },
  capacity: () => get<CapacityView>("/v1/capacity"),
  fit: (body: FitInput) => send<FitView>("POST", "/v1/capacity/fit", body),
  forecast: () => get<ForecastView>("/v1/capacity/forecast"),
};

/** An environment's suggestions; every card and the list share one request, refreshed by insight.updated. */
export function useSuggestions(envId: string | undefined, enabled = true) {
  const qc = useQueryClient();
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    // cancelRefetch false: every card hears the event, only one request goes out.
    if (envId && ev.kind === "insight.updated") void qc.invalidateQueries({ queryKey: insightKey.env(envId) }, { cancelRefetch: false });
  });
  return useQuery({ queryKey: insightKey.env(envId ?? ""), queryFn: () => insightApi.list(envId!), enabled: !!envId && enabled, retry: false });
}
