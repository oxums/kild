// The REST seam for BuildKit's layers (core/api/ops_layers*.go), like cache/api.ts.
// Mock (?mock=1): src/mock/layers.ts, loaded on first use.
import { bootMode } from "@/app/boot";
import { call, get, post } from "../api";
import type { KeepInput, LayerDetail, LayerFreed, LayerListInput, LayerMap, LayerPage, LayerPreview, LayerRulesEffect, LayerRulesView, LayerService, RulesChange, Selection, ServiceCache, ServiceCacheClear, ServiceCacheCleared, StepsInput, StepsView } from "./types";

export interface LayersApi {
  map(projectId?: string): Promise<LayerMap>;
  list(input: LayerListInput): Promise<LayerPage>;
  layer(cache: string, id: string): Promise<LayerDetail>;
  services(): Promise<LayerService[]>;
  steps(input: StepsInput): Promise<StepsView>;
  preview(sel: Selection): Promise<LayerPreview>;
  cleanup(token: string, confirm?: string): Promise<LayerFreed>;
  rules(projectId?: string): Promise<LayerRulesView>;
  previewRules(change: RulesChange): Promise<LayerRulesEffect>;
  saveRules(change: RulesChange): Promise<LayerRulesView>;
  keep(input: KeepInput): Promise<void>;
  /** The build cache of one service (core/api/ops_service_cache.go). */
  service(id: string): Promise<ServiceCache>;
  previewClear(id: string): Promise<ServiceCacheClear>;
  clear(id: string, token: string): Promise<ServiceCacheCleared>;
  share(id: string): Promise<void>;
}

const query = (o: Record<string, string | number | undefined>) => {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== "") q.set(k, String(v));
  return q.size ? `?${q}` : "";
};
const enc = encodeURIComponent;

const live: LayersApi = {
  map: (projectId) => get(`/v1/cache/map${query({ projectId })}`),
  list: (i) => get(`/v1/cache/layers${query({ ...i })}`),
  layer: (cache, id) => get(`/v1/cache/layers/${enc(cache)}/${enc(id)}`),
  services: async () => (await get<{ items: LayerService[] }>("/v1/cache/services")).items,
  steps: ({ projectId, serviceId, ...q }) => get(`/v1/cache/services/${enc(projectId)}/${enc(serviceId)}/steps${query(q)}`),
  preview: (sel) => post("/v1/cache/cleanup/preview", sel),
  cleanup: (token, confirm) => post("/v1/cache/cleanup", { token, ...(confirm ? { confirm } : {}) }),
  rules: (projectId) => get(`/v1/cache/rules${query({ projectId })}`),
  previewRules: (c) => post("/v1/cache/rules/preview", c),
  saveRules: async (c) => (await (await call("/v1/cache/rules", { method: "PUT", json: c })).json()) as LayerRulesView,
  keep: async (i) => void (await call("/v1/cache/keep", { method: "PUT", json: i })),
  service: (id) => get(`/v1/resources/${enc(id)}/build-cache`),
  previewClear: (id) => post(`/v1/resources/${enc(id)}/build-cache/preview`),
  clear: (id, token) => post(`/v1/resources/${enc(id)}/build-cache/clear`, { token }),
  share: async (id) => void (await call(`/v1/resources/${enc(id)}/build-cache/share`, { method: "POST" })),
};

let mock: Promise<LayersApi> | null = null;
let override: LayersApi | null = null;
const backend = (): Promise<LayersApi> => (override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/layers").then((m) => m.mockLayers())) : Promise.resolve(live));

/** Tests: replace the backend. */
export function setLayersApi(a: LayersApi | null) {
  override = a;
}

/** Every method waits for the backend (live or mock) and calls it. */
export const layersApi = new Proxy({} as LayersApi, {
  get: (_, k: keyof LayersApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as LayersApi;
