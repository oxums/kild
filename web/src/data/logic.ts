// Pure logic of the Data tab: classification badges, query history, cell
// formatting, exports, Redis labels and the starter query for an object.
// Everything here is tested in logic.test.ts.
import { ApiError } from "@/api/api";
import type { Classification, Column, DbObject, Engine, Extension, Result } from "./types";

// ---------------------------------------------------------------- classify badge

export type BadgeTone = "idle" | "read" | "write" | "danger";

/** What the console shows next to the editor for a classification (none yet: idle). */
export function badgeOf(c: Classification | null | undefined): { tone: BadgeTone; label: string; reason: string } {
  if (!c) return { tone: "idle", label: "", reason: "" };
  if (c.dangerous) return { tone: "danger", label: "dangerous", reason: c.reason ?? "This statement is destructive." };
  if (c.write) return { tone: "write", label: "writes", reason: c.reason ?? "This statement changes data." };
  return { tone: "read", label: "reads", reason: c.reason ?? "Only reads; runs in Read-only mode." };
}

/** Which confirmation running `c` in Write mode needs. */
export function confirmKind(c: Classification | null | undefined): "none" | "plain" | "typed" {
  if (!c?.write) return "plain"; // Write mode always confirms: classify is static and may miss a write
  return c.dangerous ? "typed" : "plain";
}

// ---------------------------------------------------------------- history

/** Adds q at the front (most recent first), dropping an older copy, keeping at most max. */
export function pushHistory(list: readonly string[], q: string, max: number): string[] {
  const t = q.trim();
  if (!t || max <= 0) return max <= 0 ? [] : list.slice(0, max);
  return [t, ...list.filter((x) => x !== t)].slice(0, max);
}

/**
 * Moves through history from index i (-1: the draft in the editor). Up (dir 1)
 * goes older, down (-1) newer; it stops at both ends.
 */
export function historyStep(length: number, i: number, dir: 1 | -1): number {
  return Math.max(-1, Math.min(length - 1, i + dir));
}

// ---------------------------------------------------------------- cells

export type CellKind = "null" | "number" | "bool" | "json" | "string";

export function cellKind(v: unknown): CellKind {
  if (v === null || v === undefined) return "null";
  if (typeof v === "number" || typeof v === "bigint") return "number";
  if (typeof v === "boolean") return "bool";
  if (typeof v === "object") return "json";
  return "string";
}

/** One-line display text of a value. */
export function cellDisplay(v: unknown, nullText: string): string {
  switch (cellKind(v)) {
    case "null":
      return nullText;
    case "json":
      return JSON.stringify(v);
    case "string":
      return (v as string).replace(/\r?\n/g, "↵ ");
    default:
      return String(v);
  }
}

/** Text a value copies as: raw strings, compact JSON, NULL as empty. */
export function cellText(v: unknown): string {
  const k = cellKind(v);
  if (k === "null") return "";
  if (k === "json") return JSON.stringify(v);
  return String(v);
}

/** A value worth opening in the expand popover: JSON, or long or multi-line text. */
export function expandable(v: unknown, longAt = 60): boolean {
  const k = cellKind(v);
  if (k === "json") return true;
  return k === "string" && ((v as string).length > longAt || (v as string).includes("\n") || parseJson(v as string) !== undefined);
}

/** A string that holds a JSON object or array, parsed; undefined otherwise. */
export function parseJson(s: string): unknown {
  const t = s.trim();
  if (!(t.startsWith("{") && t.endsWith("}")) && !(t.startsWith("[") && t.endsWith("]"))) return undefined;
  try {
    return JSON.parse(t) as unknown;
  } catch {
    return undefined;
  }
}

const NUMERIC_TYPE = /^(u?int\d*|integer|bigint|smallint|tinyint|mediumint|numeric|decimal|real|float\d*|double( precision)?|money|serial|bigserial|oid|seconds|number|long)$/i;

/** Right-align a column: its type is numeric, or every non-null value in the sample is a number. */
export function isNumeric(col: Column, rows: readonly unknown[][], index: number): boolean {
  if (col.type && NUMERIC_TYPE.test(col.type.trim())) return true;
  let seen = 0;
  for (const r of rows.slice(0, 200)) {
    const v = r[index];
    if (v === null || v === undefined) continue;
    if (typeof v !== "number") return false;
    seen++;
  }
  return seen > 0;
}

/** Starting column widths from the header and a sample of rows, in px. */
export function autoWidths(cols: readonly Column[], rows: readonly unknown[][], min: number, max: number, charPx = 7, pad = 22): number[] {
  return cols.map((c, i) => {
    let chars = c.name.length + (c.type ? c.type.length * 0.7 + 1 : 0);
    for (const r of rows.slice(0, 60)) chars = Math.max(chars, Math.min(200, cellDisplay(r[i], "NULL").length));
    return Math.round(Math.max(min, Math.min(max, chars * charPx + pad)));
  });
}

// ---------------------------------------------------------------- export

/** Rows as objects keyed by column name (a lone document column becomes the document itself). */
export function rowsToObjects(cols: readonly Column[], rows: readonly unknown[][]): unknown[] {
  if (cols.length === 1 && cols[0]!.name === "document") return rows.map((r) => r[0]);
  return rows.map((r) => Object.fromEntries(cols.map((c, i) => [c.name, r[i] ?? null])));
}

const csvField = (s: string) => (/[",\r\n]/.test(s) || /^\s|\s$/.test(s) ? `"${s.replace(/"/g, '""')}"` : s);

/** RFC 4180 CSV with a header row; NULL is an empty field, JSON values are compact JSON. */
export function toCSV(cols: readonly Column[], rows: readonly unknown[][]): string {
  const lines = [cols.map((c) => csvField(c.name)).join(",")];
  for (const r of rows) lines.push(cols.map((_, i) => csvField(cellText(r[i]))).join(","));
  return lines.join("\r\n");
}

export function toJSON(cols: readonly Column[], rows: readonly unknown[][]): string {
  return JSON.stringify(rowsToObjects(cols, rows), null, 2);
}

/** One column's values, one per line. */
export function columnText(rows: readonly unknown[][], index: number): string {
  return rows.map((r) => cellText(r[index])).join("\n");
}

/** Tab-separated row (pastes into spreadsheets as cells). */
export function rowText(row: readonly unknown[]): string {
  return row.map((v) => cellText(v).replace(/[\t\r\n]+/g, " ")).join("\t");
}

// ---------------------------------------------------------------- redis

export type RedisType = "string" | "hash" | "list" | "set" | "zset" | "stream" | string;

/** A key's TTL: null (expired since listing), -1 (no expiry) or seconds left. */
export function ttlLabel(ttl: unknown): string {
  if (ttl === null || ttl === undefined) return "gone";
  const s = Number(ttl);
  if (!Number.isFinite(s) || s < 0) return "∞";
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 86400) return `${Math.floor(s / 3600)}h`;
  return `${Math.floor(s / 86400)}d`;
}

const units: Record<string, [string, string]> = {
  hash: ["field", "fields"],
  list: ["item", "items"],
  set: ["member", "members"],
  zset: ["member", "members"],
  stream: ["entry", "entries"],
};

export function redisSize(type: RedisType, size: unknown): string {
  if (size === null || size === undefined) return "";
  const n = Number(size);
  if (type === "string") return n < 1024 ? `${n} B` : n < 1 << 20 ? `${(n / 1024).toFixed(1)} KB` : `${(n / (1 << 20)).toFixed(1)} MB`;
  const u = units[type];
  return u ? `${n.toLocaleString()} ${n === 1 ? u[0] : u[1]}` : String(n);
}

/** How to show a key's value: one string (as text or JSON) or a grid of its parts. */
export function redisValueView(r: Result): { kind: "text"; text: string; json?: unknown } | { kind: "grid" } {
  if (r.columns.length === 1 && r.columns[0]!.name === "value" && r.rows.length === 1) {
    const text = String(r.rows[0]![0] ?? "");
    const json = parseJson(text);
    return json === undefined ? { kind: "text", text } : { kind: "text", text, json };
  }
  return { kind: "grid" };
}

/** Redis rows of the key list as objects. */
export interface RedisKey {
  key: string;
  type: RedisType;
  ttl: number | null;
  size: number | null;
}
export function redisKeys(r: Result): RedisKey[] {
  const at = (n: string) => r.columns.findIndex((c) => c.name === n);
  const [k, t, ttl, size] = [at("key"), at("type"), at("ttl"), at("size")];
  return r.rows.map((row) => ({ key: String(row[k]), type: String(row[t] ?? ""), ttl: (row[ttl] as number | null) ?? null, size: (row[size] as number | null) ?? null }));
}

/** A plain word searches keys containing it; glob characters are used as typed. */
export const scanPattern = (q: string) => (!q.trim() ? "*" : /[*?[]/.test(q) ? q.trim() : `*${q.trim()}*`);

/** A redis-cli argument, quoted when it has spaces or quotes. */
export const quoteArg = (s: string) => (/^[^\s"']+$/.test(s) ? s : `"${s.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"`);

/** The console command that reads a key of this type. */
export function readCommand(k: Pick<RedisKey, "key" | "type">): string {
  const key = quoteArg(k.key);
  switch (k.type) {
    case "string":
      return `GET ${key}`;
    case "hash":
      return `HGETALL ${key}`;
    case "list":
      return `LRANGE ${key} 0 99`;
    case "set":
      return `SMEMBERS ${key}`;
    case "zset":
      return `ZRANGE ${key} 0 99 WITHSCORES`;
    case "stream":
      return `XRANGE ${key} - + COUNT 100`;
  }
  return `TYPE ${key}`;
}

// ---------------------------------------------------------------- objects

export const objectId = (o: Pick<DbObject, "schema" | "name">) => (o.schema ? `${o.schema}.${o.name}` : o.name);

const pgIdent = (s: string) => (/^[a-z_][a-z0-9_$]*$/.test(s) ? s : `"${s.replace(/"/g, '""')}"`);
const myIdent = (s: string) => (/^[A-Za-z_][A-Za-z0-9_$]*$/.test(s) ? s : `\`${s.replace(/`/g, "``")}\``);

/** A starter query that reads the object, in the engine's console language. */
export function starterQuery(engine: Engine, o: Pick<DbObject, "schema" | "name">, limit = 100): string {
  switch (engine) {
    case "postgres":
      return `SELECT * FROM ${o.schema && o.schema !== "public" ? `${pgIdent(o.schema)}.` : ""}${pgIdent(o.name)} LIMIT ${limit};`;
    case "mysql":
      return `SELECT * FROM ${o.schema ? `${myIdent(o.schema)}.` : ""}${myIdent(o.name)} LIMIT ${limit};`;
    case "mongo":
      return JSON.stringify({ find: o.name, filter: {}, limit });
    case "redis":
      return `SCAN 0 MATCH * COUNT ${limit}`;
    case "couchdb":
      return `POST /${encodeURIComponent(o.name)}/_find\n${JSON.stringify({ selector: {}, limit })}`;
    case "qdrant":
      return `POST /collections/${encodeURIComponent(o.name)}/points/scroll\n${JSON.stringify({ limit, with_payload: true })}`;
  }
  return "";
}

/** Engines whose rows are JSON documents: the browser opens them as JSON first. */
export const documentEngine = (e: Engine) => e === "mongo" || e === "couchdb" || e === "qdrant";

/** What the object list calls its objects. */
export function objectNoun(e: Engine): { one: string; many: string } {
  if (e === "couchdb") return { one: "database", many: "Databases" };
  if (e === "mongo" || e === "qdrant") return { one: "collection", many: "Collections" };
  return { one: "table", many: "Tables" };
}

/** The console's placeholder: what a statement looks like for this engine. */
export function consoleHint(engine: Engine): string {
  switch (engine) {
    case "redis":
      return "GET user:1   ·   HGETALL session:abc   ·   SCAN 0 MATCH user:* COUNT 100";
    case "mongo":
      return '{"find": "users", "filter": {"active": true}, "limit": 20}';
    case "couchdb":
      return 'POST /orders/_find   {"selector": {"status": "open"}, "limit": 20}   ·   GET /_all_dbs';
    case "qdrant":
      return 'POST /collections/docs/points/query   {"query": [0.1, 0.2], "limit": 5}   ·   GET /collections';
    case "mysql":
    case "postgres":
      return "SELECT * FROM users WHERE created_at > now() - interval '1 day';";
  }
  return "";
}

export function rowCount(n: number): string {
  if (n < 0) return "–";
  if (n < 1000) return String(n);
  if (n < 1e6) return `${(n / 1000).toFixed(n < 10_000 ? 1 : 0)}k`;
  return `${(n / 1e6).toFixed(n < 1e7 ? 1 : 0)}m`;
}

// ---------------------------------------------------------------- extensions

/** Filtered by name, title or comment; installed first (when asked), then available, then the ones needing another image; by name within. */
export function sortExtensions(list: readonly Extension[], q: string, installedFirst: boolean): Extension[] {
  const t = q.trim().toLowerCase();
  const rank = (x: Extension) => (installedFirst && x.installedVersion ? 0 : x.available ? 1 : 2);
  return list
    .filter((x) => !t || `${x.name} ${x.title ?? ""} ${x.comment ?? ""}`.toLowerCase().includes(t))
    .sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name));
}

// ---------------------------------------------------------------- resources

const GUESS: [RegExp, Engine][] = [
  [/postgres|postgis|timescale|pgvector|supabase\/postgres/i, "postgres"],
  [/mysql|mariadb|percona/i, "mysql"],
  [/redis|valkey|keydb|dragonfly/i, "redis"],
  [/mongo|ferretdb/i, "mongo"],
  [/couchdb/i, "couchdb"],
  [/qdrant/i, "qdrant"],
];

/** The engine a resource probably runs, from its image or logo, before the server's answer (menus, palette). */
export function guessEngine(r: { source?: { image?: string }; icon?: { kind: string; value: string }; ha?: { part: string } } | undefined): Engine {
  if (r?.ha?.part === "database" || r?.ha?.part === "member") return "postgres"; // the group's image may have any name
  const hay = `${r?.source?.image ?? ""} ${r?.icon?.kind === "svgl" ? r.icon.value : ""}`;
  return GUESS.find(([re]) => re.test(hay))?.[1] ?? "";
}

// ---------------------------------------------------------------- errors

/** Title and detail to show inline, never a bare "Error". */
export function problemOf(err: unknown): { title: string; detail: string; code?: string } {
  if (err instanceof ApiError) return { title: err.message, detail: err.detail ?? "", code: err.code };
  if (err instanceof Error) return { title: "Something went wrong", detail: err.message };
  return { title: "Something went wrong", detail: String(err) };
}
