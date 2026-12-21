// The webhook inspector's REST seam (core/api/ops_inspector.go, D210). Same
// transport as queues and dns: session cookie, Idempotency-Key on POST (a
// replay pressed twice delivers once), problems as ApiError with the server's
// what / why / fix. Live: capture.recorded, capture.dropped and
// capture_url.changed on env.<id> (queries.ts).
// shortcut: hand-written fetch calls until `just gen` ships the inspector operations to web/src/gen; then call the generated sdk.
import { enc, get, send } from "@/envs/api";
import type { CaptureDetail, CaptureList, CapturePage, CaptureQuery, CaptureURL, CaptureURLInput, ReplayInput } from "./types";

const qs = (q: Record<string, string | number | boolean | undefined>) => {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(q)) if (v !== undefined && v !== "" && v !== false) p.set(k, String(v));
  const s = p.toString();
  return s ? `?${s}` : "";
};
const env = (id: string) => `/v1/environments/${enc(id)}`;

export const inspectorApi = {
  /** A service's recordings, its capture rules and what the caller may do. */
  list: (serviceId: string, q: CaptureQuery = {}) => get<CaptureList>(`/v1/services/${enc(serviceId)}/captures${qs({ ...q })}`),
  /** A capture URL's recordings. */
  urlCaptures: (envId: string, urlId: string, q: CaptureQuery = {}) => get<CapturePage>(`${env(envId)}/capture-urls/${enc(urlId)}/captures${qs({ ...q })}`),
  /** One recording; reveal shows masked values (Edit, audited); raw adds the stored bytes as base64. */
  get: (envId: string, id: string, reveal = false, raw = false) => get<CaptureDetail>(`${env(envId)}/captures/${enc(id)}${qs({ reveal, raw })}`),
  curl: async (envId: string, id: string, base: string, reveal = false) => (await get<{ command: string }>(`${env(envId)}/captures/${enc(id)}/curl${qs({ base, reveal })}`)).command,
  remove: (envId: string, id: string) => send<void>("DELETE", `${env(envId)}/captures/${enc(id)}`),
  clear: async (serviceId: string) => (await send<{ deleted: number }>("POST", `/v1/services/${enc(serviceId)}/captures/clear`)).deleted,
  replay: (envId: string, id: string, input: ReplayInput) => send<CaptureDetail>("POST", `${env(envId)}/captures/${enc(id)}/replay`, input),

  urls: async (envId: string) => (await get<CaptureURL[] | null>(`${env(envId)}/capture-urls`)) ?? [],
  createURL: (envId: string, input: CaptureURLInput) => send<CaptureURL>("POST", `${env(envId)}/capture-urls`, input),
  updateURL: (envId: string, id: string, input: CaptureURLInput) => send<CaptureURL>("PUT", `${env(envId)}/capture-urls/${enc(id)}`, input),
  rotateURL: (envId: string, id: string) => send<CaptureURL>("POST", `${env(envId)}/capture-urls/${enc(id)}/rotate`),
  deleteURL: (envId: string, id: string) => send<void>("DELETE", `${env(envId)}/capture-urls/${enc(id)}`),
};

export const inspectorKey = {
  all: ["inspector"] as const,
  service: (serviceId: string) => ["inspector", "service", serviceId] as const,
  list: (serviceId: string, filter: string) => ["inspector", "service", serviceId, filter] as const,
  url: (urlId: string) => ["inspector", "url", urlId] as const,
  urlList: (urlId: string, filter: string) => ["inspector", "url", urlId, filter] as const,
  detail: (id: string, reveal: boolean) => ["inspector", "detail", id, reveal] as const,
  urls: (envId: string) => ["inspector", "urls", envId] as const,
};
