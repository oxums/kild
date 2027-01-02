// Pure key-value logic: variable names, key rules, values, expiry, paging and
// snippets. No React and no requests, so every rule here is pinned by
// logic.test.ts. Numbers, base64 and hex come from the queue package's logic.
import { envNames } from "@/lib/envnames";
import { bytes } from "@/lib/format";
import { compact, fromBase64, toBase64 } from "@/queues/logic";
import type { KVKey, KVKeyPage, KVValue } from "./types";

export { compact, fromBase64, hexDump, span, toBase64, typedName } from "@/queues/logic";

// ---- Connect to key-value ----

/** The two variables Connect to key-value stages: variable name → the store's exported key. */
export function connectVariables(kvName: string): Record<string, string> {
  const n = envNames(kvName, "kv");
  return { [n.url]: "KV_URL", [n.token]: "KV_TOKEN" };
}

/** A variable reference another service pastes: `${{ cache.KV_URL }}`. */
export const reference = (kvName: string, key: string) => `\${{ ${kvName}.${key} }}`;

// ---- keys and namespaces (the contract's rules, so a dialog refuses a bad key before sending) ----

const utf8 = new TextEncoder();
export const byteLength = (s: string) => utf8.encode(s).length;

/**
 * A key as text to copy: bytes that were not UTF-8 are stored as U+10FF80 to U+10FFFF (byte = code point minus
 * 0x10FF00) and read as \xNN, the way redis-cli prints them. Requests always carry the key itself.
 */
export const keyText = (key: string) => key.replace(/[\u{10FF80}-\u{10FFFF}]/gu, (c) => `\\x${(c.codePointAt(0)! - 0x10ff00).toString(16)}`);

const NAMED: Record<string, string> = { "\n": "\\n", "\r": "\\r", "\t": "\\t" };
/**
 * A key as shown: keyText, and what would be invisible or reorder the line made visible too: control characters,
 * zero-width and direction marks, and spaces at either end ("" and " " must not look alike). Emoji joiners stay.
 */
export function shownKey(key: string): string {
  const text = keyText(key).replace(/^\s+|\s+$/g, (s) => s.replaceAll(" ", "␣"));
  // oxlint-disable-next-line no-control-regex -- matching control characters is the point
  return text.replace(/[\u0000-\u001F\u007F-\u00A0\u061C\u200B\u200E\u200F\u2028-\u202E\u2060-\u2069\uFEFF]/g, (c) => {
    const n = c.charCodeAt(0);
    return NAMED[c] ?? (n < 0x80 ? `\\x${n.toString(16).padStart(2, "0")}` : `\\u${n.toString(16).padStart(4, "0")}`);
  });
}

// oxlint-disable-next-line no-control-regex -- matching control characters is the point
const controlChars = /[\u0000-\u001F\u007F-\u009F]/;
const loneSurrogate = /[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]/;

/** Why a store would refuse a key, or null: any UTF-8 goes, as Redis clients write it. */
export function keyError(key: string, maxBytes = 2048): string | null {
  if (!key) return "Name the key.";
  if (loneSurrogate.test(key)) return "The key is not valid UTF-8 (a broken emoji or a pasted half character). Retype it.";
  const n = byteLength(key);
  if (n > maxBytes) return `The key is ${n} bytes; keys take at most ${maxBytes} (kv.key.max_bytes). Shorten it, or keep long data in the value.`;
  return null;
}

/** What a key that a URL path can't carry means for Kild's SDKs, or null (ValidKey in plugins/kv/builtin). */
export function keyWarning(key: string): string | null {
  if (controlChars.test(key) || key.startsWith("/") || key.includes("//") || key.split("/").some((s) => s === "." || s === ".."))
    return "Redis clients can use it. Kild's SDKs can't: a URL path would lose part of it.";
  return null;
}

/** Why a namespace would be refused, or null. "" is the default namespace. */
export function namespaceError(ns: string): string | null {
  if (!ns) return null;
  if (loneSurrogate.test(ns)) return "The namespace is not valid UTF-8. Retype it.";
  if (byteLength(ns) > 128) return "Namespaces take at most 128 bytes. Shorten it.";
  if (controlChars.test(ns)) return "Namespaces can't hold control characters. Remove them.";
  return null;
}

/** How a namespace reads in the picker and in sentences. */
export const nsLabel = (ns: string) => (ns ? ns : "default");

// ---- values ----

export const isJsonType = (ct: string) => /^application\/([\w.+-]+\+)?json\b/i.test(ct.trim());
export const isTextType = (ct: string) => /^text\//i.test(ct.trim());

export type DecodedValue = { kind: "json"; text: string } | { kind: "text"; text: string } | { kind: "binary"; bytes: Uint8Array } | { kind: "empty" };

const strict = new TextDecoder("utf-8", { fatal: true });
// C0 controls other than tab, newline and carriage return mark a value as binary.
// oxlint-disable-next-line no-control-regex -- matching control characters is the point
const binaryControls = /[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F]/;

/** What a value holds: JSON (pretty-printed), text, raw bytes, or nothing. JSON null is a value, not nothing. */
export function decodeValue(v: Pick<KVValue, "value" | "text" | "data">): DecodedValue {
  if ("value" in v && v.value !== undefined) return { kind: "json", text: JSON.stringify(v.value, null, 2) };
  if (v.text !== undefined) return v.text ? { kind: "text", text: v.text } : { kind: "empty" };
  if (!v.data) return { kind: "empty" };
  let raw: Uint8Array;
  try {
    raw = fromBase64(v.data);
  } catch {
    return { kind: "text", text: v.data }; // not base64 after all: show what came
  }
  try {
    const text = strict.decode(raw);
    if (!binaryControls.test(text)) return { kind: "text", text };
  } catch {
    // not UTF-8: binary
  }
  return { kind: "binary", bytes: raw };
}

/** What Copy value puts on the clipboard: the text as shown, or base64 for binary. */
export function valueText(v: Pick<KVValue, "value" | "text" | "data">): string {
  const d = decodeValue(v);
  return d.kind === "binary" ? toBase64(d.bytes) : d.kind === "empty" ? "" : d.text;
}

/** The value's bytes, for Download. */
export function valueBytes(v: Pick<KVValue, "value" | "text" | "data">): Uint8Array {
  const d = decodeValue(v);
  return d.kind === "binary" ? d.bytes : d.kind === "empty" ? new Uint8Array() : utf8.encode(d.kind === "json" ? JSON.stringify(JSON.parse(d.text)) : d.text);
}

/** Why a text is not JSON ("Line 2, column 5: …" when the engine says where), or null when it parses. */
export function jsonProblem(text: string): string | null {
  try {
    JSON.parse(text);
    return null;
  } catch (e) {
    const msg = (e instanceof Error ? e.message : String(e)).replace(/^JSON\.parse: |^JSON Parse error: /, "");
    const lc = /line (\d+) column (\d+)/i.exec(msg);
    const pos = /position (\d+)/i.exec(msg);
    let where = "";
    if (lc) where = `Line ${lc[1]}, column ${lc[2]}: `;
    else if (pos) {
      const before = text.slice(0, Number(pos[1]));
      const line = before.split("\n").length;
      where = `Line ${line}, column ${before.length - before.lastIndexOf("\n")}: `;
    }
    return `Not valid JSON. ${where}${msg.replace(/\s*\(line \d+ column \d+\)|\s*(at|in JSON at) position \d+.*$/i, "")}`;
  }
}

/** The JSON text formatted with two spaces, or the text unchanged when it doesn't parse. */
export function formatJson(text: string): string {
  try {
    return JSON.stringify(JSON.parse(text), null, 2);
  } catch {
    return text;
  }
}

/** A one-line preview of a key's value for its row. */
export function previewOf(k: Pick<KVKey, "preview" | "size" | "contentType">, max = 80): string {
  if (!k.size) return "(empty)";
  if (k.preview === undefined) return `${bytes(k.size)} ${isJsonType(k.contentType) || isTextType(k.contentType) ? "of text" : "binary"}`;
  const one = k.preview.replace(/\s+/g, " ").trim();
  return one.length > max ? `${one.slice(0, max - 1)}…` : one;
}

/** A file name for a downloaded value: the key's last segment, made safe. */
export function downloadName(key: string, contentType: string): string {
  const last = key.split("/").filter(Boolean).at(-1) ?? "value";
  const safe = last.replace(/[^\w.-]+/g, "_").slice(0, 120) || "value";
  if (/\.\w{1,8}$/.test(safe)) return safe;
  return safe + (isJsonType(contentType) ? ".json" : isTextType(contentType) ? ".txt" : ".bin");
}

/** The export's file name: `<store>.ndjson`, with the namespace when only one is exported. */
export const exportName = (name: string, ns?: string) => `${name}${ns ? `-${ns.replace(/[^\w.-]+/g, "_")}` : ""}.ndjson`;

// ---- expiry ----

/** Milliseconds left before a key expires; null when it never does. */
export const msLeft = (expiresAt: string | undefined, now: number) => (expiresAt ? Date.parse(expiresAt) - now : null);

const pad = (n: number) => String(n).padStart(2, "0");

/** A countdown for the Expires column: "42s", "4m 03s", "3h 12m", "5d 04h", "expired". At most 7 characters. */
export function countdown(ms: number | null): string {
  if (ms === null) return "never";
  if (ms <= 0) return "expired";
  const s = Math.ceil(ms / 1000);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${pad(s % 60)}s`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ${pad(Math.floor((s % 3600) / 60))}m`;
  const d = Math.floor(s / 86400);
  return d < 100 ? `${d}d ${pad(Math.floor((s % 86400) / 3600))}h` : `${compact(d)}d`;
}

const UNIT_MS: Record<string, number> = { s: 1000, m: 60_000, h: 3_600_000, d: 86_400_000, w: 604_800_000 };

/** "90s", "5m", "1.5h", "2d", "1w", or a bare number of seconds → milliseconds. Null when it doesn't parse or is not above zero. */
export function parseDuration(s: string): number | null {
  const m = /^\s*(\d+(?:\.\d+)?)\s*([smhdw]?)\s*$/i.exec(s);
  if (!m) return null;
  const ms = Math.round(Number(m[1]) * UNIT_MS[(m[2] || "s").toLowerCase()]!);
  return ms > 0 ? ms : null;
}

/** A duration as the shortest preset-style label: 60000 → "1m", 90000 → "90s". */
export function durationLabel(ms: number): string {
  for (const u of ["w", "d", "h", "m"] as const) if ((ms % UNIT_MS[u]!) === 0) return `${ms / UNIT_MS[u]!}${u}`;
  return `${Math.round(ms / 1000)}s`;
}

/** The Set expiry presets from ui.kv.expire_presets: valid ones only, each once, shortest first. */
export function parsePresets(s: string): number[] {
  const out = new Set<number>();
  for (const part of s.split(",")) {
    const ms = parseDuration(part);
    if (ms !== null && ms >= 1000) out.add(ms);
  }
  return [...out].sort((a, b) => a - b);
}

// ---- paging ----

/** The pages of an infinite list as one list, each key once (a store without ordered lists may repeat one). */
export function flatten(pages: readonly KVKeyPage[] | undefined): KVKey[] {
  const seen = new Set<string>();
  const out: KVKey[] = [];
  for (const p of pages ?? [])
    for (const k of p.items) {
      if (seen.has(k.key)) continue;
      seen.add(k.key);
      out.push(k);
    }
  return out;
}

/** The cursor for the page after `last`; undefined on the last page (no cursor, an empty page, or a cursor seen before). */
export function nextCursor(last: KVKeyPage, all: readonly KVKeyPage[]): string | undefined {
  if (!last.next || !last.items.length) return undefined;
  if (all.slice(0, -1).some((p) => p.next === last.next)) return undefined;
  return last.next;
}

/** Pages without the named keys (after a delete), so the list drops them at once. */
export function withoutKeys(pages: readonly KVKeyPage[], keys: ReadonlySet<string>): KVKeyPage[] {
  return pages.map((p) => ({ ...p, items: p.items.filter((k) => !keys.has(k.key)) }));
}

/** Pages with one key's row updated (after a save or Set expiry), so the list shows it without a refetch. */
export function patchKey(pages: readonly KVKeyPage[], key: string, patch: Partial<KVKey>): KVKeyPage[] {
  return pages.map((p) => (p.items.some((k) => k.key === key) ? { ...p, items: p.items.map((k) => (k.key === key ? { ...k, ...patch } : k)) } : p));
}

/** Selected keys still on screen, so a bulk action never acts on a key the list no longer shows. */
export const visibleSelection = (selected: ReadonlySet<string>, shown: readonly KVKey[]) => shown.filter((k) => selected.has(k.key)).map((k) => k.key);

// ---- snippets (Connect tab and the empty state) ----

export type SnippetLang = "go" | "ts" | "python" | "curl";

/** A ready-to-paste example reading the variables Connect stages. */
export function snippet(lang: SnippetLang, kvName: string): string {
  const n = envNames(kvName, "kv");
  const name = JSON.stringify(kvName);
  switch (lang) {
    case "go":
      return `import "github.com/oxums/kild/sdk/kv"

// Reads ${n.url} and ${n.token}.
store, err := kv.FromEnv(${name})
if err != nil { log.Fatal(err) }
_, err = store.Put(ctx, "user/42", map[string]any{"plan": "pro"}, kv.PutOptions{TTL: time.Hour})
user, err := store.Get(ctx, "user/42") // kv.ErrNotFound when missing`;
    case "ts":
      return `import { KV } from "@kild/kv";

// npm install @kild/kv. Reads ${n.url} and ${n.token}.
const store = KV.fromEnv(${name});
await store.put("user/42", { plan: "pro" }, { ttl: 3600 });
const user = await store.get("user/42"); // null when missing`;
    case "python":
      return `from kild_kv import KV

# pip install kild-kv. Reads ${n.url} and ${n.token}.
store = KV.from_env(${name})
store.put("user/42", {"plan": "pro"}, ttl=3600)
user = store.get("user/42")  # None when missing`;
    case "curl":
      return `curl -X PUT "$${n.url}/keys/hello" -H "Authorization: Bearer $${n.token}" -H "Content-Type: text/plain" -d 'world'`;
  }
}
