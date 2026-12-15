// Staged changes as small YAML-like documents, one field per line, so the
// review sheet can diff old against new text (@pierre/diffs, ./DiffView).
// Pure and React-free: unit-tested in diff.test.ts.
import type { JsonSchema, Resource, StagedChange } from "@/api/types";
import { formatBytes, formatDuration, layout } from "@/forms/validate";

// Inline diff for one-line values: the shared prefix and suffix stay plain,
// the middle is what changed.
export function inlineDiff(a: string, b: string): { prefix: string; removed: string; added: string; suffix: string } {
  if (a === "" || b === "") return { prefix: "", removed: a, added: b, suffix: "" };
  let p = 0;
  const max = Math.min(a.length, b.length);
  while (p < max && a[p] === b[p]) p++;
  let s = 0;
  while (s < max - p && a[a.length - 1 - s] === b[b.length - 1 - s]) s++;
  return { prefix: a.slice(0, p), removed: a.slice(p, a.length - s), added: b.slice(p, b.length - s), suffix: a.slice(a.length - s) };
}

export interface DocOptions {
  /** Show variable and x-secret values; else a fixed-length mask (hides the length too). */
  reveal: boolean;
  /** Sizes, durations and x-ui units in human form ("1gib") instead of the raw number. */
  human: boolean;
  /** Resource id → name, for references. */
  nameOf?: (id: string) => string | undefined;
}

export const MASK = "••••••";

/** A string as a YAML scalar: plain when that reads back as the same string, else double-quoted. */
function str(s: string): string {
  const plain =
    s !== "" &&
    s.trim() === s &&
    !/[\n\r\t]|: | #|:$/.test(s) &&
    !/^[-?:,[\]{}#&*!|>'"%@`]/.test(s) &&
    !/^(true|false|yes|no|on|off|null|~|[-+]?(\d[\d_]*)?\.?\d+(e[-+]?\d+)?|0x[\da-f]+|\.inf|\.nan)$/i.test(s);
  return plain ? s : JSON.stringify(s);
}

function num(n: number, s: JsonSchema | undefined, o: DocOptions): string {
  if (!o.human || !s) return String(n);
  const ui = s["x-ui"];
  switch (ui?.widget) {
    case "bytes":
      return formatBytes(n) || String(n);
    case "duration":
      return formatDuration(n) || String(n);
    case "rate":
      return n === 0 ? "unlimited" : `${formatBytes(n)}/s`;
  }
  if (s.format === "duration") return formatDuration(n) || String(n);
  return ui?.unit ? `${n} ${ui.unit}` : String(n);
}

/** Object keys in schema order (x-ui group, then order), then any the schema doesn't know, as given. */
function keysOf(v: Record<string, unknown>, s: JsonSchema | undefined): { key: string; group: string }[] {
  const out: { key: string; group: string }[] = [];
  const seen = new Set<string>();
  if (s?.properties) {
    const l = layout(s);
    for (const g of [...l.basic, ...l.advanced])
      for (const f of g.fields)
        if (f.key in v && v[f.key] !== undefined) {
          out.push({ key: f.key, group: g.name });
          seen.add(f.key);
        }
  }
  for (const k of Object.keys(v)) if (!seen.has(k) && v[k] !== undefined) out.push({ key: k, group: "" });
  return out;
}

/** `key: value` lines at `indent`. Objects and lists nest by two spaces; multi-line strings use a `|` block. */
function field(key: string, v: unknown, s: JsonSchema | undefined, indent: string, o: DocOptions, secret = false, groups = false): string[] {
  const head = `${indent}${key}:`;
  if (secret || s?.["x-secret"]) return [`${head} ${o.reveal && typeof v === "string" ? str(v) : MASK}`];
  if (v === null) return [`${head} null`];
  if (typeof v === "string" && v.includes("\n")) return [`${head} |`, ...v.replace(/\n$/, "").split("\n").map((l) => `${indent}  ${l}`)];
  if (Array.isArray(v)) {
    if (!v.length) return [`${head} []`];
    return [head, ...v.flatMap((x) => item(x, s?.items, `${indent}  `, o))];
  }
  if (typeof v === "object" && v) {
    const ks = keysOf(v as Record<string, unknown>, s);
    if (!ks.length) return [`${head} {}`];
    const lines = [head];
    let group = "";
    for (const k of ks) {
      if (groups && k.group && k.group !== group) lines.push(`${indent}  # ${k.group}`);
      group = k.group;
      lines.push(...field(k.key, (v as Record<string, unknown>)[k.key], s?.properties?.[k.key], `${indent}  `, o));
    }
    return lines;
  }
  return [`${head} ${scalar(v, s, o)}`];
}

function scalar(v: unknown, s: JsonSchema | undefined, o: DocOptions): string {
  if (typeof v === "number") return num(v, s, o);
  if (typeof v === "string") return str(v);
  return String(v);
}

function item(v: unknown, s: JsonSchema | undefined, indent: string, o: DocOptions): string[] {
  if (typeof v === "object" && v && !Array.isArray(v)) {
    const ks = keysOf(v as Record<string, unknown>, s);
    if (!ks.length) return [`${indent}- {}`];
    const lines = ks.flatMap((k) => field(k.key, (v as Record<string, unknown>)[k.key], s?.properties?.[k.key], `${indent}  `, o));
    return [`${indent}- ${lines[0]!.trimStart()}`, ...lines.slice(1)];
  }
  if (Array.isArray(v)) return [`${indent}- ${JSON.stringify(v)}`];
  return [`${indent}- ${v === null ? "null" : scalar(v, s, o)}`];
}

/** A sealed variable as staged: its value is ciphertext and is never shown or copied. */
export const isSealed = (v: unknown) => !!v && typeof v === "object" && !!(v as { sealed?: unknown }).sealed;

/** A variable's value as the API sends it: a string, or `{ value, sealed }`. */
function varValue(v: unknown): { value?: string; sealed: boolean } {
  if (v && typeof v === "object") {
    const x = v as { value?: unknown; sealed?: boolean };
    return { value: x.value === undefined ? undefined : String(x.value), sealed: !!x.sealed };
  }
  return { value: v === undefined || v === null ? undefined : String(v), sealed: v === MASK };
}

function varLine(name: string, v: unknown, o: DocOptions, note?: string): string[] {
  const { value, sealed } = varValue(v);
  if (value === undefined && !sealed) return [];
  if (sealed || !o.reveal || value === undefined) return [`${name}: ${MASK}${note ? `  # ${note}` : ""}`];
  return field(name, value, undefined, "", o);
}

type ResourceLike = Partial<Resource> & { variables?: Record<string, unknown> };

/** A whole resource (staged create or delete): identity first, then config in schema order, then variables. */
export function resourceDoc(r: ResourceLike, o: DocOptions): string {
  const lines: string[] = [];
  const put = (k: string, v: unknown) => v !== undefined && v !== "" && v !== null && lines.push(...field(k, v, undefined, "", o));
  put("name", r.name);
  put("kind", r.kind);
  put("image", r.source?.image);
  put("repo", r.source?.repo);
  put("branch", r.source?.branch);
  put("hostname", r.internalHost ?? r.hostname);
  put("url", r.url);
  if (r.volumes?.length) put("volumes", r.volumes.map((v) => ({ name: v.name, mountPath: v.mountPath, size: formatBytes(v.sizeBytes) })));
  if (r.references?.length) put("references", r.references.map((id) => o.nameOf?.(id) ?? id));
  if (r.config && Object.keys(r.config).length) lines.push(...field("config", r.config, r.configSchema ?? { properties: {} }, "", o, false, true));
  const vars = Object.keys(r.variables ?? {}).toSorted();
  if (vars.length) lines.push("variables:", ...vars.flatMap((k) => varLine(k, r.variables![k], o).map((l) => `  ${l}`)));
  return lines.join("\n");
}

/** One edited field ("config.memoryLimit", "variables.PORT", "source"…) as `key: value` lines; "" when unset. */
export function fieldDoc(path: string, v: unknown, schema: JsonSchema | undefined, o: DocOptions, note?: string): string {
  if (v === undefined) return "";
  const dot = path.indexOf(".");
  const root = dot < 0 ? path : path.slice(0, dot);
  const key = dot < 0 ? path : path.slice(dot + 1);
  if (root === "variables") return varLine(key, v, o, note).join("\n");
  if (root === "config") return field(key, v, schema?.properties?.[key], "", o).join("\n");
  if (root === "references" && Array.isArray(v)) return field(key, v.map((id: string) => o.nameOf?.(id) ?? id), undefined, "", o).join("\n");
  return field(key, v, undefined, "", o).join("\n");
}

/**
 * Old and new text of a change: null for the side that doesn't exist (a create has no old file,
 * a delete no new one). An update of a hidden variable notes which side is which, so the
 * two masks still read as a change.
 */
export function changeDocs(c: StagedChange, schema: JsonSchema | undefined, o: DocOptions): { before: string | null; after: string | null } {
  // Create/delete rows don't carry the schema (D87): the caller passes the kind's.
  if (c.op === "create") return { before: null, after: resourceDoc({ configSchema: schema, ...(c.after as ResourceLike) }, o) };
  if (c.op === "delete") return { before: resourceDoc({ configSchema: schema, ...(c.before as ResourceLike) }, o), after: null };
  const both = c.before !== undefined && c.after !== undefined;
  return {
    before: fieldDoc(c.path, c.before, schema, o, both ? "old value" : undefined),
    after: fieldDoc(c.path, c.after, schema, o, both ? "new value" : undefined),
  };
}

/** The raw value a change sets (or removes, for a delete), for the clipboard: strings as-is, the rest as JSON. */
export function rawValue(c: StagedChange): string {
  const v = c.op === "delete" ? c.before : c.after;
  if (v === undefined || v === null || isSealed(v)) return "";
  return typeof v === "string" ? v : JSON.stringify(v, null, 2);
}

/**
 * A stacked line diff with every line shown: shared head and tail lines are context, the middle is
 * removed then added. The placeholder while the diff library loads, so it reserves the right height.
 */
export function lineDiff(before: string | null, after: string | null): { type: "context" | "removed" | "added"; text: string }[] {
  const a = before ? before.split("\n") : [];
  const b = after ? after.split("\n") : [];
  let p = 0;
  while (p < a.length && p < b.length && a[p] === b[p]) p++;
  let s = 0;
  while (s < a.length - p && s < b.length - p && a[a.length - 1 - s] === b[b.length - 1 - s]) s++;
  const ctx = (l: string[]) => l.map((text) => ({ type: "context" as const, text }));
  return [
    ...ctx(a.slice(0, p)),
    ...a.slice(p, a.length - s).map((text) => ({ type: "removed" as const, text })),
    ...b.slice(p, b.length - s).map((text) => ({ type: "added" as const, text })),
    ...ctx(a.slice(a.length - s)),
  ];
}
