// Pure logic for the webhooks screen: format detection (mirror of
// core/webhooks/format.go), health, delivery status, filters and cache
// reducers, the headers editor, curl export and a small JSON tokenizer. No React.
import type { DeliveryPage, DeliveryStatus, EffectiveFormat, Format, Webhook, WebhookAttempt, WebhookDelivery, WebhookDeliverySummary, WebhookInput } from "./types";

// ---------------------------------------------------------------- format

const DISCORD_HOSTS = ["discord.com", "discordapp.com", "canary.discord.com", "ptb.discord.com", "canary.discordapp.com", "ptb.discordapp.com"];

/** What `auto` resolves to for a URL; the server's EffectiveFormat, rule for rule. */
export function effectiveFormat(format: Format | "" | undefined, raw: string): EffectiveFormat {
  if (format && format !== "auto") return format;
  let u: URL;
  try {
    u = new URL(raw.trim());
  } catch {
    return "standard";
  }
  const host = u.hostname.toLowerCase();
  if (host === "hooks.slack.com" || host === "hooks.slack-gov.com") return "slack";
  if (DISCORD_HOSTS.includes(host) && u.pathname.includes("/api/") && u.pathname.includes("/webhooks/")) return "discord";
  return "standard";
}

/** Whether its receiver can check the signature. Slack and Discord never do, so their webhooks show no secret. */
export const usesSecret = (w: Webhook): boolean => w.effectiveFormat === "standard";

export const FORMAT_LABEL: Record<Format, string> = { auto: "Auto", standard: "Standard Webhooks", slack: "Slack", discord: "Discord" };
const SHORT: Record<EffectiveFormat, string> = { standard: "Standard", slack: "Slack", discord: "Discord" };

/** "auto → Slack", or the chosen format. */
export function formatBadge(format: Format, effective: EffectiveFormat): string {
  return format === "auto" ? `auto → ${SHORT[effective]}` : SHORT[effective];
}

export type UrlCheck = { level: "error" | "warn" | "ok"; text: string } | null;

/** A live hint for the URL field. The server has the last word (private addresses, webhooks.allow_http). */
export function checkUrl(raw: string): UrlCheck {
  const s = raw.trim();
  if (!s) return null;
  let u: URL;
  try {
    u = new URL(s);
  } catch {
    return { level: "error", text: "That isn't a URL yet. It starts with https://" };
  }
  if (u.protocol === "http:") return { level: "warn", text: "Unencrypted: use https:// (the server refuses http:// unless webhooks.allow_http is on)." };
  if (u.protocol !== "https:") return { level: "error", text: `${u.protocol}// isn't supported. Use an https:// URL.` };
  if (u.username || u.password) return { level: "warn", text: "Credentials in the URL are stored in plain sight: put them in a custom header." };
  const host = u.hostname;
  if (host === "localhost" || /^(127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|169\.254\.)/.test(host) || host === "[::1]")
    return { level: "warn", text: "A private address: the server refuses it unless outbound.allowed_hosts allows it." };
  return { level: "ok", text: "" };
}

// ---------------------------------------------------------------- health

export type HealthState = "paused" | "failing" | "degraded" | "healthy" | "idle";

export interface Health {
  state: HealthState;
  /** 0–1, or null with no finished deliveries. */
  rate: number | null;
  /** The newest `max` outcomes, oldest first. */
  dots: Webhook["recent"];
}

/**
 * Paused beats everything; failing while every attempt since failingSince failed;
 * degraded under 90% success; idle before the first finished delivery.
 */
export function healthOf(w: Pick<Webhook, "paused" | "failingSince" | "recent" | "successRate">, max: number): Health {
  const dots = w.recent.slice(-Math.max(0, max));
  const rate = w.successRate ?? (w.recent.length ? w.recent.filter((r) => r.ok).length / w.recent.length : null);
  const state: HealthState = w.paused ? "paused" : w.failingSince ? "failing" : rate === null ? "idle" : rate < 0.9 ? "degraded" : "healthy";
  return { state, rate, dots };
}

/** "98%", "100%", "—"; never "100%" unless every one succeeded. */
export function rateLabel(rate: number | null): string {
  if (rate === null) return "—";
  const p = rate * 100;
  return `${p >= 99.5 && rate < 1 ? 99 : Math.round(p)}%`;
}

export const PAUSED_BY_LABEL = { user: "Paused", failures: "Paused after failures", gone: "Endpoint gone (410)" } as const;

// ---------------------------------------------------------------- deliveries

export const STATUS_LABEL: Record<DeliveryStatus, string> = { pending: "Pending", retrying: "Retrying", succeeded: "Succeeded", failed: "Failed" };
export const STATUSES: DeliveryStatus[] = ["pending", "retrying", "succeeded", "failed"];

/** "in 2m 05s", "any moment" when due, or null without a scheduled attempt. */
export function countdown(nextAttemptAt: string | undefined, now: number): string | null {
  if (!nextAttemptAt) return null;
  const ms = Date.parse(nextAttemptAt) - now;
  if (!Number.isFinite(ms)) return null;
  if (ms <= 1000) return "any moment";
  const s = Math.ceil(ms / 1000);
  if (s < 60) return `in ${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `in ${m}m ${String(s % 60).padStart(2, "0")}s`;
  const h = Math.floor(m / 60);
  if (h < 48) return `in ${h}h ${String(m % 60).padStart(2, "0")}m`;
  return `in ${Math.round(h / 24)}d`;
}

/** "203 · 84ms", "503", "timeout": the short outcome of the last attempt. */
export function outcomeLabel(d: Pick<WebhookDeliverySummary, "statusCode" | "durationMs" | "attempts" | "status">): string {
  if (!d.attempts) return d.status === "pending" ? "queued" : "—";
  const code = d.statusCode ? String(d.statusCode) : "no answer";
  return d.durationMs !== undefined ? `${code} · ${ms(d.durationMs)}` : code;
}

export const ms = (n: number) => (n < 1000 ? `${Math.round(n)}ms` : `${(n / 1000).toFixed(n < 10_000 ? 2 : 1)}s`);

export interface DeliveryFilter {
  status?: DeliveryStatus;
  eventType?: string;
}

/** Does a pattern ("*", "deployment.*", "deployment.failed") cover an event type? notify.Match. */
export function matchType(pattern: string, type: string): boolean {
  if (pattern === "*" || pattern === type) return true;
  return pattern.endsWith(".*") && type.startsWith(pattern.slice(0, -1));
}

export function matchesFilter(d: WebhookDeliverySummary, f: DeliveryFilter, webhookId?: string): boolean {
  if (webhookId && d.webhookId !== webhookId) return false;
  if (f.status && d.status !== f.status) return false;
  if (f.eventType && !matchType(f.eventType, d.eventType)) return false;
  return true;
}

export interface Pages {
  pages: DeliveryPage[];
  pageParams: (string | undefined)[];
}

/**
 * A live delivery update into a loaded log: replaced in place where it is,
 * dropped when it no longer matches the filter, new ones on top. Newest first.
 */
export function upsertDelivery<P extends Pages>(data: P | undefined, d: WebhookDeliverySummary, f: DeliveryFilter, webhookId?: string): P | undefined {
  if (!data?.pages.length) return data;
  const ok = matchesFilter(d, f, webhookId);
  let found = false;
  const pages = data.pages.map((p) => {
    if (!p.items.some((x) => x.id === d.id)) return p;
    found = true;
    // An older event (live replays, a slow answer) never overwrites a newer state.
    return { ...p, items: ok ? p.items.map((x) => (x.id === d.id && Date.parse(x.updatedAt) <= Date.parse(d.updatedAt) ? d : x)) : p.items.filter((x) => x.id !== d.id) };
  });
  if (!found && ok) {
    const [first, ...rest] = pages;
    return { ...data, pages: [{ ...first!, items: [d, ...first!.items].sort(newestFirst) }, ...rest] };
  }
  return { ...data, pages };
}

export const newestFirst = (a: { createdAt: string }, b: { createdAt: string }) => Date.parse(b.createdAt) - Date.parse(a.createdAt);

/** The summary of a full delivery (the server's Summary()). */
export function summaryOf(d: WebhookDelivery): WebhookDeliverySummary {
  const last = d.attempts.at(-1);
  return {
    id: d.id,
    webhookId: d.webhookId,
    projectId: d.projectId,
    environmentId: d.environmentId,
    eventType: d.eventType,
    test: d.test,
    status: d.status,
    attempts: d.attempts.length,
    statusCode: last?.statusCode,
    durationMs: last?.durationMs,
    error: last?.error,
    nextAttemptAt: d.nextAttemptAt,
    createdAt: d.createdAt,
    updatedAt: d.updatedAt,
  };
}

// ---------------------------------------------------------------- editor

export interface HeaderRow {
  /** Stable key for React. */
  key: string;
  name: string;
  value: string;
  /** Saved on the server under this name: an empty value keeps the stored one. */
  stored: boolean;
  /** The saved name, so renaming it back restores `stored`. */
  orig?: string;
}

const HEADER_NAME = /^[A-Za-z0-9!#$%&'*+.^_|~-]{1,100}$/;
const RESERVED = ["content-type", "content-length", "host", "transfer-encoding", "connection", "webhook-id", "webhook-timestamp", "webhook-signature"];

/** The first problem with the header rows, or null. Blank rows are ignored. */
export function headerProblem(rows: HeaderRow[], max: number): string | null {
  const used = rows.filter((r) => r.name.trim() || r.value);
  if (used.length > max) return `At most ${max} custom headers (webhooks.headers.max).`;
  const seen = new Set<string>();
  for (const r of used) {
    const n = r.name.trim();
    if (!n) return "A header has a value but no name.";
    if (!HEADER_NAME.test(n)) return `“${n}” isn't a valid header name: letters, digits and - only, no spaces.`;
    if (RESERVED.includes(n.toLowerCase())) return `${n} is set by Kild on every delivery and can't be overridden.`;
    if (seen.has(n.toLowerCase())) return `${n} is listed twice.`;
    seen.add(n.toLowerCase());
    if (/[\r\n]/.test(r.value)) return `The value of ${n} contains a line break.`;
    if (!r.value && !r.stored) return `Give ${n} a value.`;
  }
  return null;
}

/** The headers map to send: stored rows left empty keep their value (""). Renaming a stored row needs a value again. */
export function headersOf(rows: HeaderRow[]): Record<string, string> {
  const out: Record<string, string> = {};
  for (const r of rows) {
    const n = r.name.trim();
    if (n) out[n] = r.value;
  }
  return out;
}

export interface Draft {
  name: string;
  url: string;
  description: string;
  events: string[];
  environments: string[];
  format: Format;
  headers: HeaderRow[];
}

let rowSeq = 0;
export const newRow = (name = "", stored = false): HeaderRow => ({ key: `h${++rowSeq}`, name, value: "", stored, orig: stored ? name : undefined });

/** A row after its name changes: still "stored" only under its saved name. */
export const renameRow = (r: HeaderRow, name: string): HeaderRow => ({ ...r, name, stored: !!r.orig && name.trim() === r.orig });

export function draftOf(w?: Webhook): Draft {
  return {
    name: w?.name ?? "",
    url: w?.url ?? "",
    description: w?.description ?? "",
    events: w?.events ?? [],
    environments: w?.environments ?? [],
    format: w?.format ?? "auto",
    headers: (w?.headerNames ?? []).map((n) => newRow(n, true)),
  };
}

/** Field errors before the server's; keys match WebhookInput. */
export function validateDraft(d: Draft, maxHeaders: number): Record<string, string> {
  const e: Record<string, string> = {};
  if (!d.name.trim()) e.name = "Give the webhook a name, e.g. “CI bridge”.";
  if (!d.url.trim()) e.url = "Paste the URL Kild should POST to.";
  else if (checkUrl(d.url)?.level === "error") e.url = checkUrl(d.url)!.text;
  if (!d.events.length) e.events = "Pick at least one event, a group, or Everything.";
  const h = headerProblem(d.headers, maxHeaders);
  if (h) e.headers = h;
  return e;
}

/** The input to send: everything on create; only what changed on edit (headers whenever the rows changed). */
export function inputOf(d: Draft, before?: Webhook): WebhookInput {
  const full: WebhookInput = {
    name: d.name.trim(),
    url: d.url.trim(),
    description: d.description.trim(),
    events: d.events,
    environments: d.environments,
    format: d.format,
    headers: headersOf(d.headers),
  };
  if (!before) return full;
  const out: WebhookInput = {};
  if (full.name !== before.name) out.name = full.name;
  if (full.url !== before.url) out.url = full.url;
  if (full.description !== (before.description ?? "")) out.description = full.description;
  if (!sameSet(full.events!, before.events)) out.events = full.events;
  if (!sameSet(full.environments!, before.environments ?? [])) out.environments = full.environments;
  if (full.format !== before.format) out.format = full.format;
  const names = Object.keys(full.headers!);
  const changed = !sameSet(names, before.headerNames ?? []) || Object.values(full.headers!).some((v) => v !== "");
  if (changed) out.headers = full.headers;
  return out;
}

export const sameSet = (a: string[], b: string[]) => a.length === b.length && a.every((x) => b.includes(x));

/** The If-Match value for a webhook: the server's versionTag(updatedAt). */
export function etagOf(w: Pick<Webhook, "updatedAt">): string | undefined {
  const t = Date.parse(w.updatedAt);
  return Number.isFinite(t) ? `"t${t}"` : undefined;
}

// ---------------------------------------------------------------- resend presets

/** "1h, 6h, 24h, 168h" → milliseconds; bad entries are skipped. Go duration syntax (h, m, s; combinations like 1h30m). */
export function parseDurations(s: string): number[] {
  const out: number[] = [];
  for (const part of s.split(",")) {
    const t = part.trim();
    if (!t || !/^(\d+(\.\d+)?(h|m|s))+$/.test(t)) continue;
    let total = 0;
    for (const [, n, u] of t.matchAll(/(\d+(?:\.\d+)?)(h|m|s)/g)) total += Number(n) * (u === "h" ? 3_600_000 : u === "m" ? 60_000 : 1000);
    if (total > 0) out.push(total);
  }
  return out;
}

/** 3_600_000 → "1 hour", 86_400_000 → "24 hours", 604_800_000 → "7 days". */
export function spanLabel(n: number): string {
  const h = n / 3_600_000;
  if (h >= 48 && Number.isInteger(h / 24)) return `${h / 24} days`;
  if (h >= 1) return `${+h.toFixed(1)} hour${h === 1 ? "" : "s"}`;
  const m = Math.round(n / 60_000);
  return `${m} minute${m === 1 ? "" : "s"}`;
}

// ---------------------------------------------------------------- body, curl

/** Exactly what was sent, pretty-printed for reading. */
export const prettyJson = (v: unknown) => JSON.stringify(v, null, 2) ?? "null";

/** A response body: JSON pretty-printed, anything else as it came. */
export function prettyText(s: string | undefined): { text: string; json: boolean } {
  if (!s) return { text: "", json: false };
  const t = s.trim();
  if (t.startsWith("{") || t.startsWith("[")) {
    try {
      return { text: prettyJson(JSON.parse(t)), json: true };
    } catch {
      // not JSON after all
    }
  }
  return { text: s, json: false };
}

const sq = (s: string) => `'${s.replace(/'/g, `'\\''`)}'`;

/**
 * A curl command that replays an attempt: same URL, headers and body. Masked
 * custom header values stay masked (fill them in), and the signature only
 * verifies inside the receiver's timestamp tolerance.
 */
export function curlOf(d: Pick<WebhookDelivery, "body">, a: Pick<WebhookAttempt, "url" | "requestHeaders">): string {
  const lines = [`curl -i -X POST ${sq(a.url)}`];
  const skip = new Set(["content-length", "host", "user-agent", "accept-encoding"]);
  for (const k of Object.keys(a.requestHeaders).sort()) if (!skip.has(k.toLowerCase())) lines.push(`  -H ${sq(`${k}: ${a.requestHeaders[k]}`)}`);
  lines.push(`  --data-raw ${sq(JSON.stringify(d.body) ?? "null")}`);
  return lines.join(" \\\n");
}

// ---------------------------------------------------------------- JSON tokens

export type Tok = { t: "key" | "str" | "num" | "bool" | "null" | "punct" | "text"; v: string };

const TOKEN = /("(?:\\.|[^"\\])*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)|\b(true|false)\b|\b(null)\b|([{}[\],:])/g;

/** Splits JSON text into coloured runs. Unknown text passes through as "text", so it never throws. */
export function tokenize(src: string): Tok[] {
  const out: Tok[] = [];
  let last = 0;
  for (const m of src.matchAll(TOKEN)) {
    if (m.index > last) out.push({ t: "text", v: src.slice(last, m.index) });
    if (m[1] !== undefined) {
      out.push({ t: m[2] ? "key" : "str", v: m[1] });
      if (m[2]) out.push({ t: "punct", v: m[2] });
    } else if (m[3] !== undefined) out.push({ t: "num", v: m[3] });
    else if (m[4] !== undefined) out.push({ t: "bool", v: m[4] });
    else if (m[5] !== undefined) out.push({ t: "null", v: m[5] });
    else out.push({ t: "punct", v: m[6]! });
    last = m.index + m[0].length;
  }
  if (last < src.length) out.push({ t: "text", v: src.slice(last) });
  return out;
}

/** Envelope of a Standard Webhooks payload for the event picker's preview. */
export const envelopeOf = (type: string, data: unknown, at = new Date().toISOString()) => ({ type, timestamp: at, data: data ?? {} });
