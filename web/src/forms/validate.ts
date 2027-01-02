// Pure logic behind SchemaForm: which widget a schema gets, how properties are
// grouped and ordered, value parsing (durations, sizes) and validation. Kept
// free of React so it is unit-tested (SchemaForm.test.ts).
import type { JsonSchema, SchemaGroupMeta } from "@/api/types";
import { parseCron } from "./cron";

export type Widget =
  | "text"
  | "password"
  | "textarea"
  | "code"
  | "number"
  | "slider"
  | "switch"
  | "segmented"
  | "select"
  | "duration"
  | "bytes"
  | "secret"
  | "list"
  | "richselect"
  | "stringlist"
  | "cron"
  | "rate"
  | "connection"
  | "domains"
  | "json"
  | "release"
  | "staticProxy"
  | "buildcache"
  | "buildlist"
  | "vmImage"
  | "placement"
  | "gpu"
  | "swap"
  | "object";

/** Enums with at most this many options render as a segmented control; more get a select. */
export const SEGMENTED_MAX = 4;

const HINTED = [
  "text", "password", "textarea", "code", "slider", "segmented", "select", "duration", "bytes", "number",
  "richselect", "stringlist", "cron", "rate", "connection", "domains", "json", "release", "staticProxy", "buildcache", "buildlist", "vmImage", "placement", "gpu", "swap",
];

/** A string field's JSON Schema `examples`, offered as autocomplete suggestions (free text still allowed). */
export function suggestionsOf(s: JsonSchema): string[] {
  if (s.type !== undefined && s.type !== "string") return [];
  return [...new Set((s.examples ?? []).filter((x): x is string => typeof x === "string"))];
}

export function widgetFor(s: JsonSchema): Widget {
  if (s["x-secret"]) return "secret";
  const w = s["x-ui"]?.widget;
  if (w === "switch" && s.type === "boolean") return "switch";
  if (w && HINTED.includes(w)) return w as Widget;
  if (s.enum) return s.enum.length <= SEGMENTED_MAX ? "segmented" : "select";
  switch (s.type) {
    case "boolean":
      return "switch";
    case "number":
    case "integer":
      return "number";
    case "object":
      return "object";
    case "array":
      return "list";
    default:
      if (s.format === "password") return "password";
      if (s.format === "duration") return "duration";
      return "text";
  }
}

export interface FieldSpec {
  key: string;
  schema: JsonSchema;
  required: boolean;
  widget: Widget;
  group: string;
  order: number;
}

export interface FieldGroup {
  name: string;
  fields: FieldSpec[];
  meta?: SchemaGroupMeta;
}

/** Whether a field's x-ui.showIf matches the form value: `true`/`false` test truthiness, an array is "any of", else equality. */
export function isVisible(s: JsonSchema, value: Record<string, unknown> | undefined): boolean {
  const cond = s["x-ui"]?.showIf;
  if (!cond) return true;
  return Object.entries(cond).every(([k, want]) => {
    const v = value?.[k];
    if (want === true) return !!v && !(Array.isArray(v) && !v.length);
    if (want === false) return !v || (Array.isArray(v) && !v.length);
    if (Array.isArray(want)) return want.includes(v);
    return v === want;
  });
}

export interface FormSection {
  name: string;
  meta?: SchemaGroupMeta;
  basic: FieldSpec[];
  advanced: FieldSpec[];
}

/**
 * Groups as sections: each named group once, its basic fields and its x-ui.advanced ones (shown behind the
 * section's own Advanced toggle). The unnamed group leads; then x-ui.groups order; then first seen.
 */
export function sections(schema: JsonSchema): FormSection[] {
  const { basic, advanced } = layout(schema);
  const out = new Map<string, FormSection>();
  for (const g of basic) out.set(g.name, { name: g.name, meta: g.meta, basic: g.fields, advanced: [] });
  for (const g of advanced) {
    const s = out.get(g.name) ?? { name: g.name, meta: g.meta, basic: [], advanced: [] };
    s.advanced = g.fields;
    out.set(g.name, s);
  }
  const rank = (s: FormSection) => (s.name === "" ? -Infinity : (s.meta?.order ?? Number.MAX_SAFE_INTEGER));
  return [...out.values()].sort((a, b) => rank(a) - rank(b));
}

/** A short line of a section's current values for its collapsed header ("1 replica · 1gib"). */
export function summarize(fields: FieldSpec[], value: Record<string, unknown>, max = 3): string {
  const parts: string[] = [];
  for (const f of fields) {
    if (parts.length >= max) break;
    const s = f.schema;
    const v = value[f.key];
    if (!isVisible(s, value) || v === undefined || v === null || v === "" || f.widget === "secret") continue;
    const title = s.title ?? f.key;
    const unit = s["x-ui"]?.unit;
    if (typeof v === "boolean") {
      if (v) parts.push(title);
    } else if (Array.isArray(v)) {
      if (v.length) parts.push(`${v.length} ${title.toLowerCase()}`);
    } else if (typeof v === "number") {
      if (f.widget === "bytes") parts.push(formatBytes(v));
      else if (f.widget === "rate") parts.push(v ? `${formatBytes(v)}/s` : "");
      else if (f.widget === "duration") parts.push(formatDuration(v));
      else parts.push(unit ? `${v} ${unit}` : `${v} ${title.toLowerCase()}`);
    } else if (typeof v === "string") {
      const opt = s["x-ui"]?.options?.find((o) => o.value === v);
      parts.push(opt?.label ?? v);
    }
  }
  return parts.filter(Boolean).join(" · ");
}

/** The slider step a schema asks for: multipleOf, then x-ui.snap, then 1 for integers or 1/100 of the range. */
export function stepOf(s: JsonSchema): number {
  const st = s.multipleOf ?? s["x-ui"]?.snap;
  if (st && st > 0) return st;
  if (s.type === "integer") return 1;
  return s.minimum !== undefined && s.maximum !== undefined ? (s.maximum - s.minimum) / 100 : 1;
}

/** v rounded to the nearest multiple of step (counted from 0, like multipleOf), kept in [min, max]. */
export function snapTo(v: number, step: number, min: number, max: number): number {
  const s = step > 0 ? Math.round(v / step) * step : v;
  // Strip float noise (0.1 + 0.2) to the step's decimals.
  const d = step > 0 && step < 1 ? (String(step).split(".")[1]?.length ?? 0) : 0;
  const r = d ? Number(s.toFixed(d)) : s;
  return Math.min(max, Math.max(min, r));
}

/** Properties (but the x-ui.hidden ones) split into Basic and Advanced, each grouped by x-ui.group (first-seen order) and sorted by x-ui.order. */
export function layout(schema: JsonSchema): { basic: FieldGroup[]; advanced: FieldGroup[] } {
  const req = new Set(schema.required ?? []);
  const entries = Object.entries(schema.properties ?? {}).filter(([, s]) => !s["x-ui"]?.hidden);
  const specs: (FieldSpec & { advanced: boolean; i: number })[] = entries.map(([key, s], i) => ({
    key,
    schema: s,
    required: req.has(key),
    widget: widgetFor(s),
    group: s["x-ui"]?.group ?? "",
    order: s["x-ui"]?.order ?? Number.MAX_SAFE_INTEGER,
    advanced: !!s["x-ui"]?.advanced,
    i,
  }));
  const metas = schema["x-ui"]?.groups ?? {};
  const rank = (name: string) => (name === "" ? -Infinity : (metas[name]?.order ?? Number.MAX_SAFE_INTEGER));
  const build = (list: typeof specs): FieldGroup[] => {
    const groups = new Map<string, FieldSpec[]>();
    for (const f of list.toSorted((a, b) => a.order - b.order || a.i - b.i)) {
      const g = groups.get(f.group) ?? [];
      g.push(f);
      groups.set(f.group, g);
    }
    // The unnamed group always leads; then x-ui.groups order; then first seen (stable sort).
    return [...groups].map(([name, fields]) => ({ name, fields, meta: metas[name] })).toSorted((a, b) => rank(a.name) - rank(b.name));
  };
  return { basic: build(specs.filter((f) => !f.advanced)), advanced: build(specs.filter((f) => f.advanced)) };
}

// ---- durations: "30s", "1m30s", "500ms", "2h", "1d" ↔ milliseconds ----

const durUnits: Record<string, number> = { ms: 1, s: 1000, m: 60_000, h: 3_600_000, d: 86_400_000 };
const durRe = /(\d+(?:\.\d+)?)\s*(ms|s|m|h|d)/gy;

export function parseDuration(text: string): number | null {
  const t = text.toLowerCase().replace(/\s+/g, "");
  if (!t) return null;
  if (/^\d+(\.\d+)?$/.test(t)) return Number(t) * 1000; // bare number = seconds
  durRe.lastIndex = 0;
  let total = 0;
  let m: RegExpExecArray | null;
  let end = 0;
  while ((m = durRe.exec(t))) {
    total += Number(m[1]) * durUnits[m[2]!]!;
    end = durRe.lastIndex;
  }
  return end > 0 && end === t.length ? Math.round(total) : null;
}

export function formatDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return "";
  if (ms === 0) return "0s";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  let rest = Math.round(ms);
  let out = "";
  for (const [u, v] of [["d", 86_400_000], ["h", 3_600_000], ["m", 60_000], ["s", 1000], ["ms", 1]] as const) {
    if (rest >= v) {
      out += `${Math.floor(rest / v)}${u}`;
      rest %= v;
    }
  }
  return out;
}

// ---- sizes: "512mb", "1.5gb", "4GiB" ↔ bytes (binary: gb and gib both mean 2^30, as Railway shows them) ----

const sizeUnits: Record<string, number> = {
  b: 1, kb: 1024, mb: 1024 ** 2, gb: 1024 ** 3, tb: 1024 ** 4, k: 1024, m: 1024 ** 2, g: 1024 ** 3, t: 1024 ** 4,
  kib: 1024, mib: 1024 ** 2, gib: 1024 ** 3, tib: 1024 ** 4,
};

export function parseBytes(text: string): number | null {
  const m = /^(\d+(?:\.\d+)?)\s*([a-z]*)$/i.exec(text.trim());
  if (!m) return null;
  const unit = (m[2] || "b").toLowerCase();
  const f = sizeUnits[unit];
  return f ? Math.round(Number(m[1]) * f) : null;
}

export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return "";
  // The shortest text that parses back to the same number (1073741824 → 1gb).
  const exact = Object.entries(sizeUnits)
    .filter(([u, v]) => u.length > 1 && n >= v)
    .map(([u, v]) => `${+(n / v).toFixed(2)}${u}`)
    .filter((t) => parseBytes(t) === n)
    .sort((a, b) => a.length - b.length)[0];
  if (exact) return exact;
  for (const [u, v] of [["tb", 1024 ** 4], ["gb", 1024 ** 3], ["mb", 1024 ** 2], ["kb", 1024]] as const) {
    if (n >= v) return `${+(n / v).toFixed(2)}${u}`;
  }
  return `${n}b`;
}

// ---- validation ----

export function isEmpty(v: unknown): boolean {
  return v === undefined || v === null || v === "" || (Array.isArray(v) && v.length === 0);
}

/** A secret field's stored value: anything non-empty means "set" (the server never returns the real value). */
export function secretIsSet(v: unknown): boolean {
  return !isEmpty(v) && v !== false;
}

/** The first problem with one value, written for people, or null. */
export function validateValue(s: JsonSchema, v: unknown, required: boolean): string | null {
  if (isEmpty(v)) return required ? "Required" : null;
  const w = widgetFor(s);
  if (w === "duration" && typeof v === "string" && parseDuration(v) === null) return "Use a duration like 30s, 5m or 1h";
  if ((w === "bytes" || w === "rate") && typeof v === "string" && parseBytes(v) === null) return "Use a size like 512mb or 2gb";
  if (w === "cron" && typeof v === "string") {
    const c = parseCron(v);
    if ("error" in c) return c.error;
  }
  if (s.type === "number" || s.type === "integer") {
    const n = typeof v === "number" ? v : Number(v);
    if (!Number.isFinite(n)) return "Must be a number";
    if (s.type === "integer" && !Number.isInteger(n)) return "Must be a whole number";
    const shown = (x: number) => (w === "duration" ? formatDuration(x) : w === "bytes" ? formatBytes(x) : String(x));
    if (s.minimum !== undefined && n < s.minimum) return `At least ${shown(s.minimum)}`;
    if (s.maximum !== undefined && n > s.maximum) return `At most ${shown(s.maximum)}`;
    if (s.multipleOf && Math.abs(n / s.multipleOf - Math.round(n / s.multipleOf)) > 1e-9) return `Use steps of ${s.multipleOf}`;
  }
  if (typeof v === "string" && w !== "secret") {
    if (s.minLength !== undefined && v.length < s.minLength) return `Use at least ${s.minLength} characters`;
    if (s.maxLength !== undefined && v.length > s.maxLength) return `Use at most ${s.maxLength} characters`;
    if (s.pattern) {
      let re: RegExp | null = null;
      try {
        re = new RegExp(s.pattern, "u");
      } catch {
        re = null; // a broken pattern in a component schema must not block the form
      }
      if (re && !re.test(v)) return s["x-ui"]?.help ? `Doesn't match: ${s["x-ui"].help}` : "Doesn't match the expected format";
    }
    if (s.format === "uri" && !/^[a-z][a-z0-9+.-]*:\/\/\S+$/i.test(v)) return "Use a full URL, like https://example.com";
    if (s.format === "email" && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(v)) return "Use an email address, like you@example.com";
  }
  if (s.enum && !s.enum.includes(v)) return "Pick one of the options";
  return null;
}

/** Every problem in an object value, keyed by dotted path. Empty when valid. Fields hidden by x-ui.hidden or x-ui.showIf are skipped. */
export function validateAll(schema: JsonSchema, value: Record<string, unknown> | undefined, prefix = ""): Record<string, string> {
  const out: Record<string, string> = {};
  const req = new Set(schema.required ?? []);
  const seen = shallowDefaults(schema, value);
  for (const [k, s] of Object.entries(schema.properties ?? {})) {
    if (s["x-ui"]?.hidden || !isVisible(s, seen)) continue;
    const v = value?.[k];
    const path = prefix + k;
    if (s.type === "object" && s.properties) {
      if (isEmpty(v) && req.has(k)) out[path] = "Required";
      else if (s["x-ui"]?.widget === "json") {
        // One text box: its inner problems show on it, path first.
        const inner = Object.entries(validateAll(s, v as Record<string, unknown> | undefined));
        if (inner.length) out[path] = inner.map(([p, e]) => `${p}: ${e}`).join("; ");
      } else Object.assign(out, validateAll(s, v as Record<string, unknown> | undefined, `${path}.`));
      continue;
    }
    const e = validateValue(s, v, req.has(k));
    if (e) out[path] = e;
  }
  return out;
}

/** The value with top-level defaults filled in where unset: what the server will act on, so what showIf tests. */
export function shallowDefaults(schema: JsonSchema, value: Record<string, unknown> | undefined): Record<string, unknown> {
  const out = { ...value };
  for (const [k, s] of Object.entries(schema.properties ?? {})) if (out[k] === undefined && s.default !== undefined) out[k] = s.default;
  return out;
}

/** The schema's defaults filled into a value (for new component instances). */
export function withDefaults(schema: JsonSchema, value: Record<string, unknown> = {}): Record<string, unknown> {
  const out = { ...value };
  for (const [k, s] of Object.entries(schema.properties ?? {})) {
    if (out[k] === undefined && s.default !== undefined) out[k] = s.default;
    if (s.type === "object" && s.properties) out[k] = withDefaults(s, (out[k] as Record<string, unknown>) ?? {});
  }
  return out;
}

/** Top-level keys whose values differ (shallow JSON compare). */
export function changedKeys(a: Record<string, unknown> = {}, b: Record<string, unknown> = {}): string[] {
  const keys = new Set([...Object.keys(a), ...Object.keys(b)]);
  return [...keys].filter((k) => JSON.stringify(a[k]) !== JSON.stringify(b[k]));
}

/**
 * The form after the server's values moved from `base` to `saved` under it: the keys the user
 * edited keep their edits, every other key follows the server. Keeping the whole old form instead
 * would write a teammate's (or another tab's) change back to its old value on save.
 */
export function rebaseDraft(base: Record<string, unknown>, draft: Record<string, unknown>, saved: Record<string, unknown>): Record<string, unknown> {
  const mine = changedKeys(base, draft);
  return mine.length ? { ...saved, ...Object.fromEntries(mine.map((k) => [k, draft[k]])) } : saved;
}
