// Queue resources (P3b, D207): hand-written mirrors of the Go JSON in
// core/api/ops_queues.go and core/queues (Sample, PushState, Consumer).
// shortcut: hand-written until `just gen` puts the queue operations in web/src/gen/api; then import those types instead.

/** One metrics sample (core/queues Sample): depth now, rates a second since the previous sample. */
export interface QueueSample {
  at: string;
  ready: number;
  inflight: number;
  dead: number;
  delayed: number;
  /** Age of the oldest ready message; 0 when none waits. */
  oldestAgeMs: number;
  /** Messages published a second. */
  published: number;
  /** Messages acknowledged a second. */
  acked: number;
  /** Failed deliveries (nacks) a second. */
  failed: number;
  sizeBytes: number;
}

export interface QueueSettings {
  visibilityMs: number;
  maxAttempts: number;
  retryBaseMs: number;
  retryMaxMs: number;
  delayMs: number;
  dedupWindowMs: number;
  maxBytes: number;
}

export type PushStateName = "running" | "waiting" | "paused";

export interface QueuePushState {
  target: string;
  state: PushStateName;
  /** Why it is waiting or paused, and what to do. */
  message?: string;
  delivered: number;
  failed: number;
  lastError?: string;
  at: string;
}

export interface QueuePullClient {
  /** The client's address and user agent. */
  client: string;
  lastPull: string;
  pulls: number;
  /** A long poll of it is waiting now. */
  waiting: boolean;
}

export interface QueueFunctionConsumer {
  functionId: string;
  name: string;
  batchSize?: number;
}

/** GET /v1/queues/{id} (QueueResourceView). */
export interface QueueView {
  id: string;
  name: string;
  environmentId: string;
  /** builtin, or the q/* component instance that keeps its messages. */
  store: string;
  /** The data API address services use (QUEUE_URL). */
  url: string;
  ordering: boolean;
  settings: QueueSettings;
  stats: QueueSample;
  /** Messages in every state: what deleting it would remove after the grace period. */
  total: number;
  /** Why its storage is not ready, and what to do. */
  problem?: string;
  push: QueuePushState[];
  consumers: QueuePullClient[];
  functions: QueueFunctionConsumer[];
  tokenGeneration: number;
  /** How long its messages are kept after it is deleted (queue.delete_grace). */
  graceMs: number;
}

export type MessageState = "ready" | "inflight" | "dead";

/** One attribute: String, Number or Binary (with an optional .label), its text as value or its bytes as base64 data. */
export interface MessageAttribute {
  type: string;
  value?: string;
  data?: string;
}

/** One message, for Peek (QueueResourceMessageView). */
export interface QueueMessage {
  id: string;
  seq: number;
  state: MessageState;
  contentType: string;
  /** The body, when it is JSON. */
  body?: unknown;
  /** The body as base64, when it is not JSON. */
  data?: string;
  size: number;
  group?: string;
  dedupId?: string;
  attempts: number;
  maxAttempts: number;
  lastError?: string;
  visibleAt: string;
  createdAt: string;
  /** Message attributes, from SQS clients. */
  attributes?: Record<string, MessageAttribute>;
}

export interface MessagePage {
  items: QueueMessage[];
  /** Pass as after for the next page; absent on the last. */
  next?: number;
}

export interface MessageQuery {
  /** Empty: every state. */
  state?: MessageState | "";
  after?: number;
  limit?: number;
  /** One message by id. */
  message?: string;
}

export interface SendInput {
  body: string;
  contentType?: string;
  group?: string;
  dedupId?: string;
  delayMs?: number;
}

export interface SendResult {
  id: string;
  duplicate: boolean;
}

/** Purge: only ready, only dead, or "" for every message (in flight too). */
export type PurgeState = "ready" | "dead" | "";

export interface QueueConnection {
  url: string;
  /** May publish and consume (QUEUE_TOKEN). */
  token: string;
  /** May only publish (QUEUE_PUBLISH_TOKEN). */
  publishToken: string;
}

export interface QueueRotation {
  generation: number;
  /** Services redeployed with the new token. */
  redeployed: string[];
  /** Services that reference the queue; until redeployed they get 401. */
  connected: string[];
}

/** The live event on env.<id>: kind "queue.stats", id = the queue's id, every queue.metrics.interval. */
export interface QueueStatsEvent {
  queue: string;
  sample: QueueSample;
  /** Pull clients seen lately. */
  consumers: number;
}
