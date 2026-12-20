// Pure queue logic: names, numbers, message bodies, paging and guards. No
// React and no requests, so every rule here is pinned by logic.test.ts.
import type { MessagePage, QueueMessage, QueueSample, QueueView } from "./types";

// ---- Connect to queue ----

/**
 * The variable prefix for a queue: its name upper-cased with every run of
 * other characters as one "_" (core/api connectVars does the same), a
 * trailing "_QUEUE" dropped so "jobs-queue" gives JOBS_QUEUE_URL, not
 * JOBS_QUEUE_QUEUE_URL. A prefix that would start with a digit or with
 * KILD (reserved for Kild's own variables) gets "Q_" in front.
 */
export function queuePrefix(name: string): string {
  let p = name
    .toUpperCase()
    .replace(/[^A-Z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "");
  if (p.endsWith("_QUEUE")) p = p.slice(0, -"_QUEUE".length);
  else if (p === "QUEUE") p = "";
  if (/^\d/.test(p) || p === "KILD" || p.startsWith("KILD_")) p = `Q_${p}`;
  return p;
}

/** The two variables Connect to queue stages: variable name → the queue's exported key. */
export function connectVariables(queueName: string): Record<string, string> {
  const p = queuePrefix(queueName);
  const n = (k: string) => (p ? `${p}_${k}` : k);
  return { [n("QUEUE_URL")]: "QUEUE_URL", [n("QUEUE_TOKEN")]: "QUEUE_TOKEN" };
}

// ---- numbers ----

/** 1234 → "1.2k", 3_400_000 → "3.4m": short, for cards and badges. */
export function compact(n: number): string {
  if (!Number.isFinite(n) || n < 0) return "0";
  if (n < 1000) return String(Math.round(n));
  const [d, u] = n < 1e6 ? [1e3, "k"] : n < 1e9 ? [1e6, "m"] : [1e9, "b"];
  const v = n / d;
  return `${v < 10 ? +v.toFixed(1) : Math.round(v)}${u}`;
}

/** An age for a card: "0s", "45s", "12m", "3h", "2d". Never wider than 3 characters below 100 days. */
export function ageShort(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 86400) return `${Math.floor(s / 3600)}h`;
  return `${Math.floor(s / 86400)}d`;
}

const unit = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;

/** A span for sentences: "7 days", "1 day 6 hours", "45 minutes", "30 seconds". The two largest units. */
export function span(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  const parts: [number, string][] = [
    [Math.floor(s / 86400), "day"],
    [Math.floor((s % 86400) / 3600), "hour"],
    [Math.floor((s % 3600) / 60), "minute"],
    [s % 60, "second"],
  ];
  const first = parts.findIndex(([n]) => n > 0);
  if (first < 0) return "0 seconds";
  const out = [unit(parts[first]![0], parts[first]![1])];
  const next = parts[first + 1];
  if (next && next[0] > 0) out.push(unit(next[0], next[1]));
  return out.join(" ");
}

/** A per-second rate: "0", "0.4/s", "12/s", "1.2k/s". */
export function perSecond(v: number): string {
  if (!Number.isFinite(v) || v <= 0) return "0";
  return v < 10 ? `${+v.toFixed(1)}/s` : `${compact(v)}/s`;
}

/** Everything that takes messages from the queue: pull clients, push targets and function triggers. */
export const consumerCount = (v: Pick<QueueView, "consumers" | "push" | "functions"> | undefined) => (v ? v.consumers.length + v.push.length + v.functions.length : 0);

// ---- message bodies ----

export type DecodedBody = { kind: "json"; text: string } | { kind: "text"; text: string } | { kind: "binary"; bytes: Uint8Array } | { kind: "empty" };

export function fromBase64(b64: string): Uint8Array {
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

export function toBase64(bytes: Uint8Array): string {
  let s = "";
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(s);
}

const utf8 = new TextDecoder("utf-8", { fatal: true });
// C0 controls other than tab, newline and carriage return mark a body as binary.
// oxlint-disable-next-line no-control-regex -- matching control characters is the point
const controls = /[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F]/;

/** What a message holds: JSON (pretty-printed), UTF-8 text, raw bytes, or nothing. */
export function decodeBody(m: Pick<QueueMessage, "body" | "data">): DecodedBody {
  if (m.body !== undefined && m.body !== null) return { kind: "json", text: JSON.stringify(m.body, null, 2) };
  if (!m.data) return { kind: "empty" };
  let bytes: Uint8Array;
  try {
    bytes = fromBase64(m.data);
  } catch {
    return { kind: "text", text: m.data }; // not base64 after all: show what came
  }
  try {
    const text = utf8.decode(bytes);
    if (!controls.test(text)) return { kind: "text", text };
  } catch {
    // not UTF-8: binary
  }
  return { kind: "binary", bytes };
}

/** What Copy body puts on the clipboard: the text as shown, or base64 for binary. */
export function bodyText(m: Pick<QueueMessage, "body" | "data">): string {
  const d = decodeBody(m);
  return d.kind === "binary" ? toBase64(d.bytes) : d.kind === "empty" ? "" : d.text;
}

/** A classic hex dump: offset, 16 bytes in hex, then printable ASCII. At most `max` bytes; `more` says how many were left out. */
export function hexDump(bytes: Uint8Array, max = Infinity): { lines: string[]; more: number } {
  const n = Math.min(bytes.length, max);
  const lines: string[] = [];
  for (let o = 0; o < n; o += 16) {
    const row = bytes.subarray(o, Math.min(o + 16, n));
    const hex = Array.from(row, (b) => b.toString(16).padStart(2, "0")).join(" ");
    const ascii = Array.from(row, (b) => (b >= 0x20 && b < 0x7f ? String.fromCharCode(b) : ".")).join("");
    lines.push(`${o.toString(16).padStart(8, "0")}  ${hex.padEnd(47)}  ${ascii}`);
  }
  return { lines, more: bytes.length - n };
}

/** A ready message that waits for its first delivery (a delay), not yet visible to consumers. */
export const isDelayed = (m: Pick<QueueMessage, "state" | "visibleAt">, now = Date.now()) => m.state === "ready" && Date.parse(m.visibleAt) > now;

/** A one-line preview of a body for a list row. */
export function preview(m: Pick<QueueMessage, "body" | "data" | "size">, max = 120): string {
  const d = decodeBody(m);
  if (d.kind === "empty") return "(empty)";
  if (d.kind === "binary") return `${m.size} bytes of binary`;
  const one = (d.kind === "json" ? JSON.stringify(JSON.parse(d.text)) : d.text).replace(/\s+/g, " ").trim();
  return one.length > max ? `${one.slice(0, max - 1)}…` : one;
}

// ---- paging ----

/** The pages of an infinite list as one list, oldest first, each message once (a message can move between pages while you scroll). */
export function flatten(pages: readonly MessagePage[] | undefined): QueueMessage[] {
  const seen = new Set<string>();
  const out: QueueMessage[] = [];
  for (const p of pages ?? [])
    for (const m of p.items) {
      if (seen.has(m.id)) continue;
      seen.add(m.id);
      out.push(m);
    }
  return out;
}

/** The cursor for the page after `last`; undefined on the last page (no next, or the server repeated a cursor). */
export function nextCursor(last: MessagePage, prev?: MessagePage): number | undefined {
  if (!last.next || !last.items.length) return undefined;
  if (prev?.next !== undefined && last.next <= prev.next) return undefined;
  return last.next;
}

/** Selected ids still on screen, so a bulk action never acts on a message the list no longer shows. */
export const visibleSelection = (selected: ReadonlySet<string>, shown: readonly QueueMessage[]) => shown.filter((m) => selected.has(m.id)).map((m) => m.id);

// ---- guards ----

/** Purge and rotate are confirmed by typing the queue's exact name (spaces around it forgiven, case not). */
export const typedName = (typed: string, name: string) => !!name && typed.trim() === name;

// ---- metrics ----

/** Appends a live sample to the history, oldest first, keeping at most `cap` and never a duplicate or older time. */
export function appendSample(list: readonly QueueSample[] | undefined, s: QueueSample, cap: number): QueueSample[] {
  const l = list ?? [];
  const last = l.at(-1);
  if (last && Date.parse(s.at) <= Date.parse(last.at)) return l as QueueSample[];
  const out = [...l, s];
  return out.length > cap ? out.slice(out.length - cap) : out;
}

/** An SVG path through the last `points` values in a w × h box, always `points` long (padded on the left) so a spring can morph it. */
export function sparkPath(values: readonly number[], points: number, w: number, h: number): string {
  const n = Math.max(2, points);
  const v = values.slice(-n);
  const pad = Array<number>(n - v.length).fill(v[0] ?? 0);
  const all = [...pad, ...v];
  const max = Math.max(1, ...all);
  return all.map((y, i) => `${i ? "L" : "M"}${+((i / (n - 1)) * w).toFixed(2)} ${+(h - 1 - (y / max) * (h - 2)).toFixed(2)}`).join(" ");
}
