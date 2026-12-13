// The object browser's pure logic, tested on its own (logic.test.ts): folder
// navigation over flat keys (prefix + delimiter "/", like the S3 console),
// rows, sort, filter, Finder-style selection, presign lifetimes and the
// canvas footer line.
import { bytes } from "@/lib/format";
import type { BucketObject, BucketUsage } from "./types";

// ---- keys and prefixes ----

/** Breadcrumbs for a prefix: the bucket root, then one per folder ("a/b/" → root, a/, a/b/). */
export function crumbs(prefix: string): { label: string; prefix: string }[] {
  const out = [{ label: "", prefix: "" }];
  let acc = "";
  for (const part of prefix.split("/").slice(0, -1)) {
    acc += `${part}/`;
    out.push({ label: part, prefix: acc });
  }
  return out;
}

/** The folder above ("a/b/" → "a/", "a/" → ""). */
export function parentOf(prefix: string): string {
  const t = prefix.endsWith("/") ? prefix.slice(0, -1) : prefix;
  const i = t.lastIndexOf("/");
  return i < 0 ? "" : t.slice(0, i + 1);
}

/** The last segment of a key, without the trailing "/" of a folder. */
export function baseName(key: string): string {
  const t = key.endsWith("/") ? key.slice(0, -1) : key;
  return t.slice(t.lastIndexOf("/") + 1);
}

export const isFolderKey = (key: string) => key.endsWith("/");

/** Why a typed folder or file name can't be used, or undefined. */
export function nameProblem(name: string, kind: "folder" | "file" = "file"): string | undefined {
  const n = name.trim();
  if (!n) return `Type a ${kind} name.`;
  if (n.startsWith("/")) return "Remove the leading /: names are relative to the current folder.";
  if (/\/\//.test(n)) return "Two slashes in a row make an empty folder name. Remove one.";
  if (n.split("/").some((s) => s === "." || s === "..")) return "“.” and “..” can't be folder names in S3 keys.";
  if (new TextEncoder().encode(n).length > 1024) return "S3 keys are at most 1024 bytes. Use a shorter name.";
  return undefined;
}

/** The key for a name typed in a folder; a folder key ends in "/". */
export function joinKey(prefix: string, name: string, folder = false): string {
  const n = name.trim().replace(/\/+$/, "");
  return `${prefix}${n}${folder ? "/" : ""}`;
}

/** The key an uploaded file gets: its path inside a dropped folder is kept. */
export function uploadKey(prefix: string, file: { name: string; webkitRelativePath?: string }, relative?: string): string {
  const rel = (relative || file.webkitRelativePath || file.name).replace(/^\/+/, "").replace(/\\/g, "/");
  return `${prefix}${rel}`;
}

// ---- rows ----

export type Row = { kind: "folder"; key: string; name: string } | { kind: "object"; key: string; name: string; obj: BucketObject };

/** Folders and objects directly under the prefix. The folder's own "prefix/" marker is not a row. */
export function toRows(prefix: string, folders: string[], objects: BucketObject[]): Row[] {
  const rows: Row[] = [];
  const seen = new Set<string>();
  for (const f of folders) {
    if (seen.has(f)) continue;
    seen.add(f);
    rows.push({ kind: "folder", key: f, name: baseName(f) });
  }
  for (const o of objects) if (o.key !== prefix && !seen.has(o.key)) rows.push({ kind: "object", key: o.key, name: baseName(o.key), obj: o });
  return rows;
}

export type SortBy = "name" | "size" | "modified" | "type";
export interface Sort {
  by: SortBy;
  dir: 1 | -1;
}

const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });
const ext = (name: string) => (name.includes(".") ? name.slice(name.lastIndexOf(".") + 1).toLowerCase() : "");

/** Folders first (Finder and every S3 console), then by the column; names compare naturally ("img2" < "img10"). */
export function sortRows(rows: Row[], s: Sort): Row[] {
  return [...rows].sort(rowCompare(s));
}

/** The comparator sortRows uses, for sorting siblings elsewhere (the object tree). */
export function rowCompare(s: Sort): (a: Row, b: Row) => number {
  const val = (r: Row): number | string =>
    r.kind === "folder" ? 0 : s.by === "size" ? r.obj.size : s.by === "modified" ? Date.parse(r.obj.lastModified) : s.by === "type" ? ext(r.name) : 0;
  return (a, b) => {
    if (a.kind !== b.kind) return a.kind === "folder" ? -1 : 1;
    if (s.by !== "name" && a.kind === "object") {
      const x = val(a);
      const y = val(b);
      const d = typeof x === "number" && typeof y === "number" ? x - y : collator.compare(String(x), String(y));
      if (d) return d * s.dir;
    }
    return collator.compare(a.name, b.name) * (s.by === "name" ? s.dir : 1);
  };
}

/** Filter by name within the folder: a substring, or a glob when it has * or ? ("*.png"). Case-insensitive. */
export function filterRows(rows: Row[], q: string): Row[] {
  const m = nameMatcher(q);
  return m ? rows.filter((r) => m(r.name)) : rows;
}

/** filterRows' test for one name; null when the query is empty. */
export function nameMatcher(q: string): ((name: string) => boolean) | null {
  const t = q.trim().toLowerCase();
  if (!t) return null;
  if (/[*?]/.test(t)) {
    const re = new RegExp(`^${t.replace(/[.+^${}()|[\]\\]/g, "\\$&").replace(/\*/g, ".*").replace(/\?/g, ".")}$`);
    return (name) => re.test(name.toLowerCase());
  }
  return (name) => name.toLowerCase().includes(t);
}

// ---- selection (Finder / Files: click, ⌘/Ctrl-click toggles, Shift-click extends from the anchor) ----

export interface Selection {
  keys: Set<string>;
  /** Where Shift-click and Shift-arrows extend from. */
  anchor: string | null;
  /** The row the keyboard is on. */
  focus: string | null;
}

export const emptySelection = (): Selection => ({ keys: new Set(), anchor: null, focus: null });

export function select(sel: Selection, order: string[], key: string, mode: "only" | "toggle" | "range"): Selection {
  if (mode === "toggle") {
    const keys = new Set(sel.keys);
    if (keys.has(key)) keys.delete(key);
    else keys.add(key);
    return { keys, anchor: key, focus: key };
  }
  if (mode === "range" && sel.anchor && order.includes(sel.anchor)) {
    const a = order.indexOf(sel.anchor);
    const b = order.indexOf(key);
    const [lo, hi] = a < b ? [a, b] : [b, a];
    return { keys: new Set(order.slice(lo, hi + 1)), anchor: sel.anchor, focus: key };
  }
  return { keys: new Set([key]), anchor: key, focus: key };
}

/** Arrow keys: the next row; Shift extends from the anchor. */
export function step(sel: Selection, order: string[], dir: 1 | -1, extend: boolean): Selection {
  if (!order.length) return sel;
  const i = sel.focus ? order.indexOf(sel.focus) : -1;
  const next = order[i < 0 ? (dir > 0 ? 0 : order.length - 1) : Math.max(0, Math.min(order.length - 1, i + dir))]!;
  return select(sel, order, next, extend && sel.anchor ? "range" : "only");
}

/** Every row selected (⌘/Ctrl+A). */
export const selectAll = (order: string[]): Selection => ({ keys: new Set(order), anchor: order[0] ?? null, focus: order.at(-1) ?? null });

// ---- presigned links ----

const UNIT: Record<string, number> = { s: 1, m: 60, h: 3600, d: 86400 };

/** "15m, 1h, 7d" → [{ seconds, label }], invalid entries dropped. */
export function parseExpiries(text: string): { seconds: number; label: string }[] {
  return text
    .split(",")
    .map((s) => s.trim().toLowerCase())
    .flatMap((s) => {
      const m = /^(\d+)\s*([smhd])$/.exec(s);
      if (!m) return [];
      const n = Number(m[1]);
      const u = m[2]!;
      const word = { s: "second", m: "minute", h: "hour", d: "day" }[u]!;
      return n > 0 ? [{ seconds: n * UNIT[u]!, label: `${n} ${word}${n === 1 ? "" : "s"}` }] : [];
    });
}

// ---- numbers ----

const fmt = new Intl.NumberFormat("en-US");
export const count = (n: number) => fmt.format(n);

/** The canvas footer: `1.2gb · 3,401 objects` and, when set, `/ 10gb` to dim. */
export function footer(usage: BucketUsage | undefined, maxBytes: number): { used: string; max: string; objects: string } {
  const used = usage ? bytes(usage.bytes, 1) : "—";
  const objects = usage ? `${count(usage.objects)} ${usage.objects === 1 ? "object" : "objects"}` : "— objects";
  return { used, max: maxBytes > 0 ? `/${bytes(maxBytes)}` : "", objects };
}

// ---- previews ----

export type PreviewKind = "image" | "video" | "audio" | "json" | "text";

const TEXT_EXT = /\.(txt|md|csv|tsv|log|ya?ml|toml|ini|env|xml|html?|css|js|mjs|ts|tsx|jsx|go|py|rs|rb|sh|sql|conf)$/i;

/** What the inline preview can show, or null (too big, or a type it can't draw). */
export function previewKind(key: string, contentType: string | undefined, size: number, max: number): PreviewKind | null {
  if (size > max) return null;
  const t = (contentType ?? "").toLowerCase();
  if (t.startsWith("image/") || /\.(png|jpe?g|gif|webp|avif|svg|ico|bmp)$/i.test(key)) return "image";
  if (t.startsWith("video/") || /\.(mp4|webm|mov|m4v)$/i.test(key)) return "video";
  if (t.startsWith("audio/") || /\.(mp3|wav|ogg|m4a|flac)$/i.test(key)) return "audio";
  if (t.includes("json") || /\.json$/i.test(key)) return "json";
  if (t.startsWith("text/") || TEXT_EXT.test(key)) return "text";
  return null;
}
