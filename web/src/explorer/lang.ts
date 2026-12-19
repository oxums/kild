// The query language on the client (core/telemetry/ql is the real parser):
// a tolerant tokenizer for highlighting, and the completion context at the
// caret for autocomplete. Both work on half-typed queries and never throw.
import type { QlSchema } from "./api";

export type TokenKind =
  | "comment"
  | "string"
  | "number"
  | "keyword"
  | "source"
  | "fn"
  | "stage"
  | "field"
  | "custom"
  | "value"
  | "op"
  | "punct"
  | "ident"
  | "space";

export interface Token {
  kind: TokenKind;
  text: string;
  start: number;
  end: number;
}

export const SOURCES = ["http", "logs", "build_logs", "spans", "traces", "metric"];
const KEYWORDS = new Set(["rollup", "by", "over", "offset", "without", "per", "to", "AND", "OR"]);
const OPS = ["!=*", "=*", "=~", "!~", ":~", "!=", ">=", "<=", "=", ":", ">", "<"];

const re = {
  space: /^\s+/,
  comment: /^--[^\n]*/,
  string: /^"(?:[^"\\]|\\.)*"?/,
  number: /^\d+(?:\.\d+)?(?:ms|s|min|h|d|w|B|kB|MB|GB|TB|KiB|MiB|GiB|TiB|%)?(?![\w.])/,
  word: /^@?[A-Za-z_*][\w.*\\/-]*/,
  value: /^[^\s{}()|,"]+/,
};

/** Splits a query into tokens; every character lands in exactly one token. */
export function tokenize(q: string): Token[] {
  const out: Token[] = [];
  let i = 0;
  // context: are we in a filter, and does the next word name a field or a value?
  const stack: ("filter" | "group")[] = [];
  let expectSource = true;
  let afterPipe = false;
  let afterRollup = false;
  let afterOp = false;
  let prevWord = "";
  const push = (kind: TokenKind, text: string) => {
    out.push({ kind, text, start: i, end: i + text.length });
    i += text.length;
  };
  while (i < q.length) {
    const rest = q.slice(i);
    const inFilter = stack.at(-1) === "filter";
    let m: RegExpMatchArray | null;
    if ((m = rest.match(re.space))) {
      push("space", m[0]);
      continue;
    }
    if ((m = rest.match(re.comment))) {
      push("comment", m[0]);
      continue;
    }
    if ((m = rest.match(re.string))) {
      push("string", m[0]);
      afterOp = false;
      continue;
    }
    const op = OPS.find((o) => rest.startsWith(o));
    if (op && (inFilter || op === "=")) {
      push("op", op);
      afterOp = inFilter;
      continue;
    }
    const c = rest[0]!;
    if ("{(".includes(c)) {
      const filter = c === "{" || (out.length > 0 && lastSignificant(out)?.kind === "source");
      stack.push(filter ? "filter" : "group");
      if (!filter) expectSource = true;
      push("punct", c);
      afterOp = false;
      continue;
    }
    if ("})".includes(c)) {
      stack.pop();
      push("punct", c);
      afterOp = false;
      continue;
    }
    if (c === "|") {
      push("punct", c);
      afterPipe = true;
      afterRollup = false;
      continue;
    }
    if (",*/+".includes(c) && !inFilter) {
      push("punct", c);
      if (c !== ",") expectSource = true;
      continue;
    }
    if (inFilter && afterOp && (m = rest.match(re.value))) {
      push(/^-?\d+(\.\d+)?[a-zA-Z%]*$/.test(m[0]) ? "number" : "value", m[0]);
      afterOp = false;
      continue;
    }
    if (!inFilter && (m = rest.match(re.number))) {
      push("number", m[0]);
      continue;
    }
    if ((m = rest.match(re.word))) {
      const w = m[0];
      let kind: TokenKind = "ident";
      if (w.startsWith("@")) kind = "custom";
      else if (inFilter) kind = KEYWORDS.has(w) ? "keyword" : "field";
      else if (expectSource && SOURCES.includes(w)) kind = "source";
      else if (afterPipe) kind = "stage";
      else if (afterRollup) kind = "fn";
      else if (KEYWORDS.has(w)) kind = "keyword";
      else if (prevWord === "metric") kind = "field";
      else if (prevWord === "by" || prevWord === "without") kind = "field";
      push(kind, w);
      if (!inFilter) {
        expectSource = false;
        afterPipe = false;
        afterRollup = w === "rollup";
        prevWord = w;
      }
      continue;
    }
    if (c === "-" && inFilter) {
      push("op", c);
      continue;
    }
    push("punct", c);
  }
  return out;
}

function lastSignificant(ts: Token[]): Token | undefined {
  for (let k = ts.length - 1; k >= 0; k--) if (ts[k]!.kind !== "space" && ts[k]!.kind !== "comment") return ts[k];
  return undefined;
}

/** The highlight class of each token kind (theme tokens, so light and dark both read). */
export const tokenClass: Record<TokenKind, string> = {
  comment: "text-fg-subtle italic",
  string: "text-[var(--color-term-cyan)]",
  number: "text-[var(--color-warning)]",
  keyword: "text-[var(--color-accent)]",
  source: "text-[var(--color-term-pink)] font-semibold",
  fn: "text-[var(--color-accent)]",
  stage: "text-[var(--color-accent)]",
  field: "text-fg",
  custom: "text-fg italic",
  value: "text-[var(--color-term-cyan)]",
  op: "text-fg-muted",
  punct: "text-fg-subtle",
  ident: "text-fg",
  space: "",
};

// ---- completion ----

export interface Completion {
  label: string;
  detail?: string;
  /** Text that replaces from..to. */
  insert: string;
}

export interface CompletionContext {
  from: number;
  to: number;
  kind: "source" | "stage" | "fn" | "field" | "value" | "label" | "metric" | "unit" | "duration" | "keyword" | "none";
  /** The source the caret is in (http, logs, metric …). */
  source?: string;
  /** For values: the field being compared. */
  field?: string;
  prefix: string;
}

const DURATIONS = ["30s", "1min", "5min", "15min", "1h", "6h", "1d"];

/** What may be typed at the caret, and the word it replaces. */
export function contextAt(q: string, caret: number): CompletionContext {
  const before = q.slice(0, caret);
  const ts = tokenize(before);
  const last = ts.at(-1);
  // the word being typed, if the caret is at the end of one
  const typing = last && last.end === caret && ["source", "fn", "stage", "field", "custom", "ident", "keyword", "value", "number"].includes(last.kind) ? last : undefined;
  const from = typing ? typing.start : caret;
  const prefix = typing ? typing.text : "";
  const prior = ts.slice(0, typing ? -1 : undefined).filter((t) => t.kind !== "space" && t.kind !== "comment");
  const prev = prior.at(-1);
  const prev2 = prior.at(-2);
  // the source of the innermost pipeline, and whether the caret is inside its filter
  let source: string | undefined;
  const stack: boolean[] = []; // true: a filter bracket
  prior.forEach((t, k) => {
    if (t.kind === "source") source = t.text;
    if (t.text === "{" || t.text === "(") stack.push(t.text === "{" || prior[k - 1]?.kind === "source");
    if (t.text === "}" || t.text === ")") stack.pop();
  });
  const inFilter = stack.at(-1) === true;
  const ctx = (kind: CompletionContext["kind"], extra: Partial<CompletionContext> = {}): CompletionContext => ({ from, to: caret, kind, source, prefix, ...extra });
  if (inFilter) {
    if (prev?.kind === "op" && prev.text !== "-") {
      const f = prior.at(-2);
      return ctx("value", { field: f?.text });
    }
    return ctx("field");
  }
  if (!prev || prev.text === "(" || ["*", "/", "+"].includes(prev.text)) return ctx("source");
  if (prev.text === "|") return ctx("stage");
  if (prev.text === "rollup") return ctx("fn");
  if (prev.text === "metric") return ctx("metric");
  if (prev.text === "by" || prev.text === "without" || (prev.text === "," && prior.some((t) => t.text === "by" || t.text === "without"))) return ctx("label");
  if (prev.text === "to") return ctx("unit");
  if (prev.text === "over" || prev.text === "offset" || prev.text === "per") return ctx("duration");
  if (prev.kind === "fn" && prev.text === "histogram" && prev2) return ctx("none");
  return ctx("keyword");
}

const startsWith = (s: string, p: string) => s.toLowerCase().startsWith(p.toLowerCase());
const has = (s: string, p: string) => s.toLowerCase().includes(p.toLowerCase());

/** Suggestions for a context: prefix matches first, then other matches. */
export function complete(c: CompletionContext, schema: QlSchema | undefined, opts: { services?: string[] } = {}): Completion[] {
  const src = schema?.sources?.find((s) => s.name === c.source);
  let items: Completion[] = [];
  switch (c.kind) {
    case "source":
      items = (schema?.sources ?? []).map((s) => ({ label: s.name, detail: s.doc, insert: s.name === "metric" ? "metric " : s.name }));
      if (!items.length) items = SOURCES.map((s) => ({ label: s, insert: s }));
      break;
    case "stage":
      items = (schema?.stages ?? []).map((s) => ({ label: s.name, detail: s.doc, insert: s.name }));
      break;
    case "fn":
      items = (schema?.rollups ?? []).map((r) => ({ label: r, insert: r === "count" ? "count" : r + "(" }));
      break;
    case "field":
      items = (src?.fields ?? []).map((f) => ({ label: f.name, detail: [f.unit, f.doc].filter(Boolean).join(" · "), insert: f.name }));
      if (src?.custom) items.push({ label: "@", detail: "Your app's own field: @key", insert: "@" });
      items.push({ label: "OR", insert: "OR " });
      break;
    case "label":
      items = (src?.fields ?? []).filter((f) => f.label).map((f) => ({ label: f.name, detail: f.doc, insert: f.name }));
      if (c.source === "metric" || !src) items = ["service", "replica", "environment", "deployment"].map((l) => ({ label: l, insert: l }));
      break;
    case "value": {
      const f = src?.fields?.find((x) => x.name === c.field);
      const vals = c.field === "service" ? (opts.services ?? []) : (f?.values ?? []);
      items = vals.map((v) => ({ label: v, insert: /[\s{}()|,]/.test(v) ? JSON.stringify(v) : v }));
      break;
    }
    case "metric":
      items = (schema?.metrics ?? []).map((m) => ({ label: m.name, detail: [m.kind, m.unit, m.doc].filter(Boolean).join(" · "), insert: m.name }));
      break;
    case "unit":
      items = (schema?.units ?? ["ms", "s", "min", "h", "%", "KiB", "MiB", "GiB"]).map((u) => ({ label: u, insert: u }));
      break;
    case "duration":
      items = DURATIONS.map((d) => ({ label: d, insert: d }));
      break;
    case "keyword":
      items = ["rollup", "by", "over", "offset", "|"].map((k) => ({ label: k, insert: k === "|" ? "| " : k + " " }));
      break;
  }
  const p = c.prefix.replace(/^@/, c.kind === "field" ? "@" : "");
  if (!p) return items;
  const first = items.filter((x) => startsWith(x.label, p) && x.label !== p);
  const rest = items.filter((x) => !startsWith(x.label, p) && has(x.label, p));
  return [...first, ...rest];
}

/** Applies a completion: the new query and caret. */
export function applyCompletion(q: string, c: CompletionContext, item: Completion): { query: string; caret: number } {
  const query = q.slice(0, c.from) + item.insert + q.slice(c.to);
  return { query, caret: c.from + item.insert.length };
}

// ---- chips ----

export interface Chip {
  title: string;
  query: string;
}

/** Reads ui.query.chips: "Title: query; Title: query". */
export function parseChips(spec: string): Chip[] {
  return spec
    .split(";")
    .map((part) => {
      const k = part.indexOf(":");
      if (k < 0) return null;
      const title = part.slice(0, k).trim();
      const query = part.slice(k + 1).trim();
      return title && query ? { title, query } : null;
    })
    .filter((c): c is Chip => c !== null);
}

/** Splits a step in ms into the "30s" / "5min" / "1h" form the status line shows. */
export function fmtStep(ms: number): string {
  if (ms % 86_400_000 === 0) return `${ms / 86_400_000}d`;
  if (ms % 3_600_000 === 0) return `${ms / 3_600_000}h`;
  if (ms % 60_000 === 0) return `${ms / 60_000}min`;
  if (ms % 1000 === 0) return `${ms / 1000}s`;
  return `${ms}ms`;
}

/** The view a query likely wants, read from its text (rows, heatmap or line). */
// shortcut: guesses from the text instead of asking the server for the result kind; the dashboard save still validates it.
export function guessViz(q: string): "rows" | "heatmap" | "line" {
  if (!/\brollup\b/.test(q)) return "rows";
  if (/\bhistogram\s*\(/.test(q) && !/\|\s*(p\d+|avg|count|sum|min|max|quantile)\b/.test(q)) return "heatmap";
  return "line";
}
