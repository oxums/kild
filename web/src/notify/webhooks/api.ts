// The webhooks REST seam (core/api/ops_webhooks.go). Live: plain fetch with
// the session cookie, an Idempotency-Key on every POST, problems mapped to the
// app's ApiError so screens show the server's what/why/fix, plus per-field
// messages of a 422 for the editor. Mock (?mock=1): ./mock.ts, loaded on first
// use so the live bundle never carries it. Same pattern as ../api.ts.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import { parseFieldErrors, withFields } from "../api";
import type { DeliveryPage, DeliveryQuery, Webhook, WebhookDelivery, WebhookEventType, WebhookInput, WebhookSecrets, WebhookWithSecret } from "./types";

export interface WebhooksApi {
  eventTypes(): Promise<WebhookEventType[]>;
  list(projectId: string): Promise<Webhook[]>;
  create(projectId: string, input: WebhookInput): Promise<WebhookWithSecret>;
  get(id: string): Promise<Webhook>;
  /** `etag`: the ETag (or updatedAt) read; the server refuses the change if the webhook changed since. */
  update(id: string, patch: WebhookInput, etag?: string): Promise<Webhook>;
  /** `confirm` is the webhook's name. */
  remove(id: string, confirm: string): Promise<void>;
  rotateSecret(id: string): Promise<WebhookWithSecret>;
  revealSecret(id: string): Promise<WebhookSecrets>;
  pause(id: string, reason?: string): Promise<Webhook>;
  resume(id: string): Promise<Webhook>;
  test(id: string): Promise<WebhookDelivery>;
  resendFailed(id: string, since: string): Promise<{ queued: number }>;
  /** One webhook's log, or every webhook of the project with `projectId`. */
  deliveries(scope: { webhookId: string } | { projectId: string }, q: DeliveryQuery): Promise<DeliveryPage>;
  delivery(id: string): Promise<WebhookDelivery>;
  redeliver(id: string): Promise<WebhookDelivery>;
}

// ---- live ----

async function call(path: string, init: RequestInit & { json?: unknown } = {}): Promise<Response> {
  const { json, ...rest } = init;
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json", ...(rest.headers as Record<string, string>) };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  if (rest.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", ...rest, headers, body: json !== undefined ? JSON.stringify(json) : rest.body });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  if (res.ok) return res;
  const text = await res.text();
  let problem: unknown = text;
  try {
    problem = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  const err = toApiError(problem, res);
  throw typeof err === "object" && err ? withFields(err, parseFieldErrors(problem)) : err;
}

const get = async <T>(path: string) => (await (await call(path)).json()) as T;
const send = async <T>(method: string, path: string, json?: unknown, headers?: Record<string, string>) => {
  const res = await call(path, { method, json: json ?? {}, headers });
  return (res.status === 204 ? undefined : await res.json()) as T;
};
const enc = encodeURIComponent;
const qs = (o: Record<string, string | number | boolean | undefined>) => {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== "" && v !== false) p.set(k, String(v));
  return p.size ? `?${p}` : "";
};
const hook = (id: string) => `/v1/webhooks/${enc(id)}`;
/** Huma lists come as a bare array; null means none. */
const arr = <T>(v: unknown): T[] => (Array.isArray(v) ? (v as T[]) : []);

const live: WebhooksApi = {
  eventTypes: async () => arr<WebhookEventType>(await get("/v1/webhooks/event-types")),
  list: async (projectId) => arr<Webhook>(await get(`/v1/projects/${enc(projectId)}/webhooks`)),
  create: (projectId, input) => send("POST", `/v1/projects/${enc(projectId)}/webhooks`, input),
  get: (id) => get(hook(id)),
  update: (id, patch, etag) => send("PATCH", hook(id), patch, etag ? { "If-Match": etag } : undefined),
  remove: (id, confirm) => send("DELETE", `${hook(id)}${qs({ confirm })}`, undefined),
  rotateSecret: (id) => send("POST", `${hook(id)}/rotate-secret`),
  revealSecret: (id) => send("POST", `${hook(id)}/reveal-secret?confirm=true`),
  pause: (id, reason) => send("POST", `${hook(id)}/pause`, { reason: reason || undefined }),
  resume: (id) => send("POST", `${hook(id)}/resume`),
  test: (id) => send("POST", `${hook(id)}/test`),
  resendFailed: (id, since) => send("POST", `${hook(id)}/resend-failed`, { since }),
  deliveries: async (scope, q) => {
    const base = "webhookId" in scope ? `${hook(scope.webhookId)}/deliveries` : `/v1/projects/${enc(scope.projectId)}/webhook-deliveries`;
    const page = await get<DeliveryPage>(`${base}${qs({ status: q.status, eventType: q.eventType, after: q.after, limit: q.limit })}`);
    return { items: page.items ?? [], next: page.next || undefined };
  },
  delivery: (id) => get(`/v1/webhook-deliveries/${enc(id)}`),
  redeliver: (id) => send("POST", `/v1/webhook-deliveries/${enc(id)}/redeliver`),
};

// ---- pick the backend ----

let mock: Promise<WebhooksApi> | null = null;
let override: WebhooksApi | null = null;
const backend = (): Promise<WebhooksApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockWebhooks())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setWebhooksApi(a: WebhooksApi | null) {
  override = a;
}

/** The webhooks API: every method waits for the backend (live or mock) and calls it. */
export const hooks = new Proxy({} as WebhooksApi, {
  get: (_, k: keyof WebhooksApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as WebhooksApi;
