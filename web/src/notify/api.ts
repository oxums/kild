// The notifications REST seam (core/notify). Live: plain fetch with the session
// cookie, an Idempotency-Key on every POST, problems mapped to the app's
// ApiError (http.ts's mapper) so screens show the server's what/why/fix, plus
// the per-field messages of a 422 kept for the channel editor.
// Mock (?mock=1): the in-browser backend in ./mock.ts, loaded on first use so
// the live bundle never carries it.
//
// Channel calls take `projectId`: undefined means my personal channels
// (/v1/me/notification-channels), a project id that project's channels.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type { Channel, ChannelCreated, ChannelInput, EventType, InboxPage, Prefs, ProjectNotificationInput, TestResult, UnreadCount } from "./types";

export interface InboxQuery {
  unread?: boolean;
  after?: string;
  limit?: number;
}

export interface NotifyApi {
  inbox(q: InboxQuery): Promise<InboxPage>;
  unreadCount(): Promise<UnreadCount>;
  markRead(ids: string[], read?: boolean): Promise<UnreadCount>;
  markAllRead(): Promise<UnreadCount>;
  clearRead(): Promise<{ deleted: number }>;
  /** Bulk delete, 1..500 ids per call; unknown ids are skipped. */
  removeMany(ids: string[]): Promise<UnreadCount>;

  prefs(): Promise<Prefs>;
  setPrefs(p: Prefs): Promise<Prefs>;
  events(): Promise<EventType[]>;

  channels(projectId?: string): Promise<Channel[]>;
  createChannel(input: ChannelInput, projectId?: string): Promise<ChannelCreated>;
  updateChannel(id: string, patch: Partial<ChannelInput>, projectId?: string): Promise<Channel>;
  /** `confirm` is the channel's name; project channels need it. */
  deleteChannel(id: string, projectId?: string, confirm?: string): Promise<void>;
  testChannel(id: string, projectId?: string): Promise<TestResult>;

  sendProjectNotification(projectId: string, input: ProjectNotificationInput): Promise<{ deduped: boolean }>;
}

// ---- field errors (422) ----

const fieldErrs = new WeakMap<object, Record<string, string>>();

/** Per-field messages of a validation problem: `errors[].location` "body.url" → { url: message }. */
export function fieldsOf(err: unknown): Record<string, string> {
  return (typeof err === "object" && err && fieldErrs.get(err)) || {};
}

/** Attaches field messages to an error (the mock uses it too). */
export function withFields<E extends object>(err: E, fields: Record<string, string>): E {
  fieldErrs.set(err, fields);
  return err;
}

export function parseFieldErrors(problem: unknown): Record<string, string> {
  const out: Record<string, string> = {};
  const errors = (problem as { errors?: { location?: string; message?: string }[] } | null)?.errors;
  for (const e of Array.isArray(errors) ? errors : []) {
    // "body.emails[1]" → "emails"
    const key = (e.location ?? "").replace(/^body\.?/, "").split(/[.[]/)[0];
    if (key && e.message && !out[key]) out[key] = e.message;
  }
  return out;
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
const send = async <T>(method: string, path: string, json?: unknown) => {
  const res = await call(path, { method, json: json ?? {} });
  return (res.status === 204 ? undefined : await res.json()) as T;
};
const enc = encodeURIComponent;
const qs = (o: Record<string, string | number | boolean | undefined>) => {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(o)) if (v !== undefined && v !== "" && v !== false) p.set(k, String(v));
  return p.size ? `?${p}` : "";
};
const chans = (projectId?: string) => (projectId ? `/v1/projects/${enc(projectId)}/notification-channels` : "/v1/me/notification-channels");

/** Lists come as `{items}` (Huma's usual shape) or a bare array; null means none. */
function list<T>(v: unknown): T[] {
  if (Array.isArray(v)) return v as T[];
  const items = (v as { items?: unknown[] } | null)?.items;
  return (Array.isArray(items) ? items : []) as T[];
}

const live: NotifyApi = {
  inbox: async (q) => {
    const page = await get<InboxPage>(`/v1/me/notifications${qs({ unread: q.unread, after: q.after, limit: q.limit })}`);
    return { items: page.items ?? [], next: page.next || undefined, unread: page.unread ?? 0 };
  },
  unreadCount: () => get("/v1/me/notifications/unread-count"),
  markRead: (ids, read = true) => send("POST", "/v1/me/notifications/read", { ids, read }),
  markAllRead: () => send("POST", "/v1/me/notifications/read-all"),
  clearRead: () => send("POST", "/v1/me/notifications/clear-read"),
  removeMany: (ids) => send("POST", "/v1/me/notifications/delete", { ids }),

  prefs: () => get("/v1/me/notification-preferences"),
  setPrefs: (p) => send("PUT", "/v1/me/notification-preferences", p),
  events: async () => list<EventType>(await get("/v1/notifications/events")),

  channels: async (projectId) => list<Channel>(await get(chans(projectId))),
  createChannel: (input, projectId) => send("POST", chans(projectId), input),
  updateChannel: (id, patch, projectId) => send("PATCH", `${chans(projectId)}/${enc(id)}`, patch),
  deleteChannel: (id, projectId, confirm) => send("DELETE", `${chans(projectId)}/${enc(id)}${qs({ confirm })}`),
  testChannel: (id, projectId) => send("POST", `${chans(projectId)}/${enc(id)}/test`),

  sendProjectNotification: (projectId, input) => send("POST", `/v1/projects/${enc(projectId)}/notifications`, input),
};

// ---- pick the backend ----

let mock: Promise<NotifyApi> | null = null;
let override: NotifyApi | null = null;
const backend = (): Promise<NotifyApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockNotify())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setNotifyApi(a: NotifyApi | null) {
  override = a;
}

/** The notifications API: every method waits for the backend (live or mock) and calls it. */
export const notify = new Proxy({} as NotifyApi, {
  get: (_, k: keyof NotifyApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as NotifyApi;
