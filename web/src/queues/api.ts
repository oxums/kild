// Queue resources REST seam (core/api/ops_queues.go, D207). Same transport
// as dns and access: session cookie, Idempotency-Key on POST, problems as
// ApiError carrying the server's what / why / fix. Live: queue.stats on
// env.<id> (queries.ts). Mock (?mock=1): src/mock/queues.ts, loaded on first use.
// shortcut: hand-written fetch calls until `just gen` has the queue operations; then call the generated sdk.
import { bootMode } from "@/app/boot";
import { enc, get, send } from "@/envs/api";
import type { MessagePage, MessageQuery, PurgeState, QueueConnection, QueueRotation, QueueSample, QueueView, SendInput, SendResult } from "./types";

export interface QueuesApi {
  view(id: string): Promise<QueueView>;
  messages(id: string, q?: MessageQuery): Promise<MessagePage>;
  send(id: string, input: SendInput): Promise<SendResult>;
  /** Dead letters back to ready (ids; none: every dead letter). Resolves to how many moved. */
  requeue(id: string, ids?: string[]): Promise<number>;
  deadLetter(id: string, ids: string[], reason?: string): Promise<number>;
  /** `confirm` must be the queue's name. */
  purge(id: string, state: PurgeState, confirm: string): Promise<number>;
  metrics(id: string): Promise<QueueSample[]>;
  connection(id: string): Promise<QueueConnection>;
  rotate(id: string, confirm: string, redeploy: boolean): Promise<QueueRotation>;
}

export const queueKey = {
  all: ["queues"] as const,
  view: (id: string) => ["queues", "view", id] as const,
  metrics: (id: string) => ["queues", "metrics", id] as const,
  messages: (id: string, state: string) => ["queues", "messages", id, state] as const,
  messagesOf: (id: string) => ["queues", "messages", id] as const,
};

/** The count of requeue, dead-letter and purge. The Go struct tags it "QueueCount" today; "count" is what the brief names. */
type Count = { count?: number; QueueCount?: number } | undefined;
const countOf = (r: Count) => r?.count ?? r?.QueueCount ?? 0;
const base = (id: string) => `/v1/queues/${enc(id)}`;

const live: QueuesApi = {
  view: (id) => get<QueueView>(base(id)),
  messages: async (id, q = {}) => {
    const p = new URLSearchParams();
    if (q.state) p.set("state", q.state);
    if (q.after) p.set("after", String(q.after));
    if (q.limit) p.set("limit", String(q.limit));
    if (q.message) p.set("message", q.message);
    const s = p.toString();
    const r = await get<{ items: MessagePage["items"] | null; next?: number }>(`${base(id)}/messages${s ? `?${s}` : ""}`);
    return { items: r.items ?? [], next: r.next || undefined };
  },
  send: (id, input) => send<SendResult>("POST", `${base(id)}/messages`, input),
  requeue: async (id, ids) => countOf(await send<Count>("POST", `${base(id)}/requeue`, ids?.length ? { ids } : {})),
  deadLetter: async (id, ids, reason) => countOf(await send<Count>("POST", `${base(id)}/dead-letter`, { ids, ...(reason ? { reason } : {}) })),
  purge: async (id, state, confirm) => countOf(await send<Count>("POST", `${base(id)}/purge`, { state, confirm })),
  metrics: async (id) => (await get<QueueSample[] | null>(`${base(id)}/metrics`)) ?? [],
  connection: (id) => get<QueueConnection>(`${base(id)}/connection`),
  rotate: (id, confirm, redeploy) => send<QueueRotation>("POST", `${base(id)}/rotate`, { confirm, redeploy }),
};

let override: QueuesApi | null = null;
let mock: Promise<QueuesApi> | null = null;
const backend = (): Promise<QueuesApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("@/mock/queues").then((m) => m.mockQueues())) : Promise.resolve(live);

/** Tests: replace the backend. */
export function setQueuesApi(a: QueuesApi | null) {
  override = a;
}

export const queuesApi = new Proxy({} as QueuesApi, {
  get: (_, k: keyof QueuesApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as QueuesApi;
