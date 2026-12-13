// The webhooks contract (core/webhooks/model.go, manage.go, catalog.go;
// routes in core/api/ops_webhooks.go). JSON, camelCase; times are RFC 3339.
// Mirrors the Go JSON field for field.

export type Format = "auto" | "standard" | "slack" | "discord";
export type EffectiveFormat = Exclude<Format, "auto">;
export type PausedBy = "user" | "failures" | "gone";
export type DeliveryStatus = "pending" | "retrying" | "succeeded" | "failed";
export type Severity = "info" | "warning" | "critical";
export type ErrorCode = "dns" | "refused" | "tls" | "timeout" | "blocked" | "http" | "gone" | "paused" | "network" | "config";

/** One finished delivery, for an endpoint's health dots. */
export interface WebhookRecent {
  deliveryId: string;
  ok: boolean;
  statusCode?: number;
  at: string;
}

/** An endpoint as the API shows it: no secrets, header values hidden. */
export interface Webhook {
  id: string;
  projectId: string;
  name: string;
  url: string;
  description?: string;
  events: string[];
  /** Only events of these environments (ids); empty: every environment. */
  environments?: string[];
  format: Format;
  /** What auto resolves to for this URL. */
  effectiveFormat: EffectiveFormat;
  /** Custom headers sent with every delivery; values are write-only. */
  headerNames?: string[];
  paused: boolean;
  pausedBy?: PausedBy;
  pausedReason?: string;
  pausedAt?: string;
  /** Every attempt since then failed. */
  failingSince?: string;
  /** After a rotation, the previous secret also signs until then. */
  prevSecretUntil?: string;
  /** The newest finished deliveries, oldest first. */
  recent: WebhookRecent[];
  /** Share of recent deliveries that succeeded, 0–1; absent with none. */
  successRate?: number;
  createdAt: string;
  updatedAt: string;
}

/** Create, or (PATCH) the fields to change. */
export interface WebhookInput {
  name?: string;
  url?: string;
  description?: string;
  events?: string[];
  environments?: string[];
  format?: Format;
  /** Replaces the set; an empty value keeps that header's stored value, a missing name removes it. */
  headers?: Record<string, string>;
  /** Create only: bring your own whsec_… secret. */
  secret?: string;
}

export interface WebhookWithSecret {
  webhook: Webhook;
  /** The whsec_… signing secret. */
  secret: string;
}

export interface WebhookSecrets {
  secret: string;
  previous?: string;
  previousExpires?: string;
}

export interface WebhookEventType {
  name: string;
  group: string;
  title: string;
  description: string;
  severity: Severity;
  /** An example data object (the payload's data field). */
  example?: unknown;
}

export interface WebhookAttempt {
  n: number;
  at: string;
  durationMs: number;
  /** A redelivery or test someone started. */
  manual?: boolean;
  url: string;
  /** Custom header values are masked. */
  requestHeaders: Record<string, string>;
  statusCode?: number;
  responseHeaders?: Record<string, string>;
  responseBody?: string;
  /** The response body was cut at webhooks.log.body_limit. */
  truncated?: boolean;
  ok: boolean;
  errorCode?: ErrorCode;
  /** What happened, why, and how to fix it. */
  error?: string;
}

/** One event sent to one endpoint; its id is the webhook-id header, the same on every attempt. */
export interface WebhookDelivery {
  id: string;
  webhookId: string;
  projectId: string;
  environmentId?: string;
  eventType: string;
  eventSeq?: number;
  test?: boolean;
  status: DeliveryStatus;
  format: EffectiveFormat;
  /** Exactly the bytes sent (JSON). */
  body: unknown;
  attempts: WebhookAttempt[];
  nextAttemptAt?: string;
  createdAt: string;
  updatedAt: string;
}

/** A delivery in lists and live events: no body, last attempt only. */
export interface WebhookDeliverySummary {
  id: string;
  webhookId: string;
  projectId: string;
  environmentId?: string;
  eventType: string;
  test?: boolean;
  status: DeliveryStatus;
  attempts: number;
  statusCode?: number;
  durationMs?: number;
  error?: string;
  nextAttemptAt?: string;
  createdAt: string;
  updatedAt: string;
}

export interface DeliveryPage {
  items: WebhookDeliverySummary[];
  next?: string;
}

export interface DeliveryQuery {
  status?: DeliveryStatus;
  /** An event type or group pattern (deployment.*). */
  eventType?: string;
  after?: string;
  limit?: number;
}
