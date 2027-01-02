// kQL on the client (core/telemetry/ql is the real parser): a tolerant
// tokenizer for highlighting, the completion context at the caret for
// autocomplete, and the edits behind the graph menus (add, move, remove,
// compare). All of it works on half-typed queries and never throws.
import type { Field } from "@/gen/api/types.gen";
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

export const SOURCES = ["http", "logs", "build_logs", "spans", "traces", "metric", "workflow_runs", "workflow_steps"];
/** Queries that have a name (D491) and what they give: failed_workflows by workflow needs no rollup. The server's list is core/telemetry/ql/ready.go. */
export const READY: Record<string, "updown" | "counter" | "histogram"> = {
  running_workflows: "updown",
  running_steps: "updown",
  sleeping_workflows: "updown",
  waiting_workflows: "updown",
  queued_workflows: "updown",
  paused_workflows: "updown",
  stopped_workflows: "updown",
  runs: "counter",
  ended_workflows: "counter",
  succeeded_workflows: "counter",
  failed_workflows: "counter",
  cancelled_workflows: "counter",
  steps: "counter",
  succeeded_steps: "counter",
  failed_steps: "counter",
  retried_steps: "counter",
  workflow_duration: "histogram",
  step_duration: "histogram",
  workflow_delay: "histogram",
};
const KEYWORDS = new Set(["rollup", "by", "over", "offset", "without", "per", "to", "as", "AND", "OR"]);
const OPS = ["!=*", "=*", "=~", "!~", ":~", "!=", ">=", "<=", "=", ":", ">", "<"];

const re = {
  space: /^\s+/,
  comment: /^--[^\n]*/,
  string: /^"(?:[^"\\]|\\[\s\S]?)*"?/,
  number: /^\d+(?:\.\d+)?(?:ms|s|min|h|d|w|B|kB|MB|GB|TB|KiB|MiB|GiB|TiB|%)?(?![\w.])/,
  word: /^@?[A-Za-z_*][\w.*\\/-]*/,
};

/** The text with its -- comments blanked, as the server reads it: they start anywhere outside quotes, also inside a word. */
const blankComments = (q: string) => q.replace(/"(?:[^"\\]|\\[\s\S]?)*"?|--[^\n]*/g, (m) => (m[0] === "-" ? " ".repeat(m.length) : m));

/** Splits a query into tokens; every character lands in exactly one token. */
export function tokenize(q: string): Token[] {
  const out: Token[] = [];
  const src = blankComments(q);
  let i = 0;
  // context: are we in a filter, and does the next word name a field or a value?
  const stack: ("}" | ")" | "group")[] = []; // a filter's entry is what ends it
  let expectSource = true;
  let afterPipe = false;
  let afterRollup = false;
  let afterOp = false;
  let prevWord = "";
  const push = (kind: TokenKind, { length }: string) => {
    out.push({ kind, text: q.slice(i, i + length), start: i, end: i + length });
    i += length;
  };
  while (i < q.length) {
    const top = stack.at(-1);
    const inFilter = top === "}" || top === ")";
    let m: RegExpMatchArray | null;
    if (src[i] === " " && (m = q.slice(i).match(re.comment))) {
      push("comment", m[0]);
      continue;
    }
    const rest = src.slice(i);
    if ((m = rest.match(re.space))) {
      // up to the next comment, which is blank here
      const n = [...m[0]].findIndex((_, k) => q[i + k] === "-");
      push("space", n < 0 ? m[0] : m[0].slice(0, n));
      continue;
    }
    if ((m = rest.match(re.string))) {
      push("string", m[0]);
      afterOp = false;
      continue;
    }
    // =* asks for any value; in =*bot the star begins the value
    const op = OPS.find((o) => rest.startsWith(o) && !(o.endsWith("*") && /[^\s)}]/.test(rest[o.length] ?? "")));
    // an unquoted value may hold anything up to a space or the bracket that ends the filter: ; & ( { and quotes too
    if (inFilter && afterOp && (m = rest.match(stack.includes("}") ? (top === "}" ? /^[^\s}]+/ : /^[^\s})]+/) : /^[^\s)]+/))) {
      push(/^-?\d+(\.\d+)?[a-zA-Z%]*$/.test(m[0]) ? "number" : "value", m[0]);
      afterOp = false;
      continue;
    }
    if (op && (inFilter || op === "=")) {
      push("op", op);
      afterOp = inFilter && !op.endsWith("*");
      continue;
    }
    const c = rest[0]!;
    if ("{(".includes(c)) {
      const before = out.at(-1);
      const filter = c === "{" || inFilter || before?.kind === "source" || isMetricName(out);
      stack.push(filter ? (c === "{" ? "}" : ")") : "group");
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
    if ((c === ";" || c === "&") && !inFilter) {
      push("punct", c); // the next query starts here
      expectSource = true;
      afterPipe = false;
      afterRollup = false;
      prevWord = "";
      continue;
    }
    if (!inFilter && (m = rest.match(re.number))) {
      push("number", m[0]);
      continue;
    }
    if ((m = rest.match(re.word))) {
      const word = m[0];
      const w = inFilter ? word : word.toLowerCase(); // AS, HTTP and COMPARE are fine; AND and OR are upper case only
      let kind: TokenKind = "ident";
      if (w.startsWith("@")) kind = "custom";
      else if (inFilter) kind = KEYWORDS.has(w) ? "keyword" : "field";
      else if (expectSource && (SOURCES.includes(w) || Object.hasOwn(READY, w))) kind = "source";
      else if (afterPipe) kind = "stage";
      else if (afterRollup) kind = "fn";
      else if (KEYWORDS.has(w)) kind = "keyword";
      else if (prevWord === "metric") kind = "field";
      else if (prevWord === "by" || prevWord === "without") kind = "field";
      push(kind, word);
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

/** Whether the last token is the cpu of `metric cpu`, right after which a ( opens a filter. */
function isMetricName(ts: Token[]): boolean {
  const [a, b, c] = ts.slice(-3);
  return c?.kind === "field" && b?.kind === "space" && a?.text.toLowerCase() === "metric";
}

function lastSignificant(ts: Token[]): Token | undefined {
  for (let k = ts.length - 1; k >= 0; k--) if (ts[k]!.kind !== "space" && ts[k]!.kind !== "comment") return ts[k];
  return undefined;
}

/**
 * A value as it stands in a filter: in quotes when it would end early, start a
 * comment, be a wildcard or make another operator (=~) otherwise. The server
 * knows \" \\ and \* in quotes.
 */
export const quoteValue = (v: string) => (/^$|^["~]|[\s{}()|,*]|--/.test(v) ? `"${v.replace(/[\\"*]/g, "\\$&")}"` : v);

// ---- several graphs (D392) ----

/** One query between the ; and & of a text, with the separator before it. */
export interface QueryPart {
  sep: "" | ";" | "&";
  /** Its text with the comments around it. */
  text: string;
  /** Where that text starts in the whole. */
  start: number;
}

/** The queries of a text, as the server counts them (graphs[].parts): a ; or & in quotes, brackets or a comment does not split, and a ; at the end is harmless. */
export function splitParts(q: string): QueryPart[] {
  const out: QueryPart[] = [];
  let sep: QueryPart["sep"] = "";
  let from = 0;
  let depth = 0;
  const put = (to: number) => {
    const raw = q.slice(from, to);
    const text = raw.trim();
    // nothing after a last ; but space and comments
    if (to === q.length && sep === ";" && !lastSignificant(tokenize(raw))) return;
    out.push({ sep, text, start: from + raw.indexOf(text) });
  };
  for (const t of tokenize(q)) {
    if (t.kind !== "punct") continue;
    if (t.text === "{" || t.text === "(") depth++;
    else if (t.text === "}" || t.text === ")") depth = Math.max(0, depth - 1);
    else if ((t.text === ";" || t.text === "&") && !depth) {
      put(t.start);
      sep = t.text;
      from = t.end;
    }
  }
  put(q.length);
  return out;
}

/** The texts of a query's graphs, each with its lines, as the ; and & say. */
export function graphTexts(q: string): string[][] {
  const out: string[][] = [];
  for (const p of splitParts(q)) {
    if (p.sep === "&") out.at(-1)!.push(p.text);
    else out.push([p.text]);
  }
  return out;
}

/** Writes graphs (each the texts of its lines) as one query, a graph per line. */
export function joinGraphs(graphs: string[][]): string {
  // a comment runs to the end of its line, so what follows needs a new one
  const glue = (a: string, b: string, sep: string) => a + (tokenize(a).at(-1)?.kind === "comment" ? "\n" : " ") + sep + b;
  return graphs.map((g) => g.reduce((a, b) => glue(a, b, "& "))).reduce((a, b) => glue(a, b, ";\n"));
}

/** The | compare of one query: how much earlier, in ms, and the text without it. */
export function readCompare(text: string): { back: number[]; bare: string } {
  const ts = tokenize(text).filter((t) => t.kind !== "space" && t.kind !== "comment");
  const back: number[] = [];
  let bare = "";
  let at = 0;
  for (let i = 0; i < ts.length; i++) {
    if (ts[i]!.text !== "|" || ts[i + 1]?.kind !== "stage" || ts[i + 1]!.text.toLowerCase() !== "compare") continue;
    let k = i + 2;
    for (; ts[k]?.kind === "number" || (ts[k]?.text === "," && ts[k + 1]?.kind === "number"); k++) if (ts[k]!.kind === "number") back.push(durationMs(ts[k]!.text));
    bare += text.slice(at, ts[i]!.start).trimEnd();
    at = ts[k - 1]!.end;
    i = k - 1;
  }
  return { back, bare: bare + text.slice(at) };
}

/** One query compared with these earlier times; none takes compare away. */
export function setCompare(text: string, back: number[]): string {
  const { bare } = readCompare(text);
  if (!back.length) return bare;
  const end = lastSignificant(tokenize(bare))?.end ?? bare.length; // before a comment at the end
  return `${bare.slice(0, end)} | compare ${back.map(fmtStep).join(", ")}${bare.slice(end)}`;
}

const DURATION_MS: Record<string, number> = { ms: 1, s: 1000, min: 60_000, h: 3_600_000, d: 86_400_000, w: 604_800_000 };

/** "1d" in ms; 0 when it is no duration. */
export function durationMs(s: string): number {
  const m = /^(\d+(?:\.\d+)?)(ms|s|min|h|d|w)$/.exec(s.trim());
  return m ? Number(m[1]) * DURATION_MS[m[2]!]! : 0;
}

const EARLIER: Record<number, string> = { 3_600_000: "an hour earlier", 86_400_000: "a day earlier", 604_800_000: "a week earlier" };
/** "a day earlier", "6h earlier". */
export const fmtEarlier = (ms: number) => EARLIER[ms] ?? `${fmtStep(ms)} earlier`;

/** The service a query is about (service=api), as it is written, or undefined. */
export function serviceOf(q: string): string | undefined {
  const ts = tokenize(q).filter((t) => t.kind !== "space" && t.kind !== "comment");
  const i = ts.findIndex((t, k) => t.kind === "field" && t.text === "service" && ts[k - 1]?.text !== "-" && ts[k + 1]?.text === "=" && ["value", "string", "number"].includes(ts[k + 2]?.kind ?? ""));
  return i < 0 ? undefined : ts[i + 2]!.text;
}

/** The query about one service only, when it names none yet. */
export function forService(q: string, service: string | undefined): string {
  if (!service || serviceOf(q)) return q;
  const ts = tokenize(q).filter((t) => t.kind !== "space" && t.kind !== "comment");
  let out = "";
  let at = 0;
  const put = (to: number, text: string) => {
    out += q.slice(at, to) + text;
    at = to;
  };
  ts.forEach((t, i) => {
    if (t.kind !== "source") return;
    const name = t.text.toLowerCase() === "metric" ? ts[++i] : t;
    if (!name) return;
    const open = ts[i + 1];
    if (open?.text !== "{" && !(open?.text === "(" && open.start === name.end)) return put(name.end, `{service=${service}}`);
    let depth = 0;
    const close = ts.slice(i + 1).find((x) => x.kind === "punct" && ("{(".includes(x.text) ? (depth++, false) : "})".includes(x.text) && --depth === 0));
    // OR next to another term needs brackets of its own
    const or = close && ts.some((x) => x.text === "OR" && x.kind === "keyword" && x.start > open.end && x.end < close.start);
    put(open.end, `service=${service} ${or ? "(" : ""}`);
    if (or) put(close.start, ")");
  });
  return out + q.slice(at);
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

export type CompletionKind = "source" | "field" | "op" | "value" | "fn" | "stage" | "keyword" | "metric" | "unit" | "duration" | "recent" | "example";

export interface Completion {
  label: string;
  kind: CompletionKind;
  /** Short text on the right of the row. */
  detail?: string;
  /** Text that replaces from..to. */
  insert: string;
  /** Where the caret lands inside `insert` (a call: between its parentheses). Default: its end. */
  caret?: number;
  /** Replaces the whole query (recent queries, examples). */
  whole?: boolean;
  /** The heading it stands under while nothing is typed. */
  group?: string;
  /** For the details panel. */
  signature?: string;
  doc?: string;
  example?: string;
  /** Indexes of the label's characters that matched what was typed. */
  match?: number[];
}

export interface CompletionContext {
  from: number;
  to: number;
  kind: "source" | "stage" | "fn" | "arg" | "field" | "op" | "value" | "label" | "metric" | "unit" | "duration" | "keyword" | "none";
  /** The source the caret is in (http, logs, metric …). */
  source?: string;
  /** For values and operators: the field being compared. */
  field?: string;
  /** For arguments: the rollup being called. */
  fn?: string;
  prefix: string;
  /** For keywords: what the caret follows (end: compare or a name, where only those and the next query fit). */
  after?: "source" | "filter" | "rollup" | "stage" | "group" | "end";
  /** Inside parentheses, where names, compare, ; and & do not belong. */
  nested?: boolean;
  /** For keywords: the ones already written in this part of the pipeline. */
  used?: string[];
  /** For keywords after a pipe: the stage they would belong to. */
  stage?: string;
  /** For stages: what flows into the pipe, so the stages that fit come first. */
  input?: "histogram" | "counter" | "series";
  /** Nothing but the word being typed is in the bar: recent queries and examples fit too. */
  whole?: boolean;
}

export interface CompleteOptions {
  services?: string[];
  /** Values seen in the data, by field (the bar fetches them for the field at the caret). */
  values?: Record<string, string[]>;
  /** Recent queries, newest first. */
  history?: string[];
  /** Most recent queries to list. */
  recentMax?: number;
}

/** Labels on Kild's metrics, for filters and by (D169). */
const METRIC_LABELS: [string, string, string][] = [
  ["service", "The service, volume or sandbox, by name or id.", "metric cpu{service=api}"],
  ["replica", "The replica number.", "metric memory | max by service, replica"],
  ["environment", "The environment id.", "metric cpu | sum by environment"],
  ["project", "The project id.", "metric services_running | sum by project"],
  ["deployment", "The deployment id.", "metric memory | max by deployment"],
  ["kind", "service or sandbox: what the workload is.", "metric memory{kind=sandbox} | sum"],
  ["backend", "The container backend instance it runs on.", "metric services_running | sum by backend"],
  ["state", "deployments: the newest deployment's state; sandboxes: the sandbox's.", "metric sandboxes | sum by state"],
  ["version", "kild_info: the Kild version.", "metric kild_info rollup last by version"],
  ["node", "host_* metrics: the machine's hostname.", "metric host_cpu_percent | max by node"],
  ["instance", "build_cache_bytes: the build cache component.", "metric build_cache_bytes | sum by instance"],
];

const DURATIONS = ["30s", "1min", "5min", "15min", "1h", "6h", "1d"];
const COMPARES = ["1d", "7d", "1h", "6h", "30d"];
const EXTRACTS = /^(p\d+|quantile|avg|sum|min|max|count)$/;

/** Whether a text ends inside quotes that are not closed yet. */
export function openQuote(before: string): boolean {
  const last = tokenize(before).at(-1);
  return last?.kind === "string" && !/^"(?:[^"\\]|\\[\s\S])*"$/.test(last.text);
}

/** What may be typed at the caret, and the word it replaces. */
export function contextAt(q: string, caret: number): CompletionContext {
  const before = q.slice(0, caret);
  const ts = tokenize(before);
  const last = ts.at(-1);
  // in a name, a text to look for or a comment there is nothing to suggest
  if (last?.kind === "comment" || openQuote(before)) return { from: caret, to: caret, kind: "none", prefix: "" };
  // the word being typed, if the caret is at the end of one
  const typing = last && last.end === caret && ["source", "fn", "stage", "field", "custom", "ident", "keyword", "value", "number"].includes(last.kind) ? last : undefined;
  const from = typing ? typing.start : caret;
  const prefix = typing ? typing.text : "";
  const words = ["source", "fn", "stage", "keyword"];
  const all = ts.slice(0, typing ? -1 : undefined).flatMap((t) => (t.kind === "space" || t.kind === "comment" ? [] : words.includes(t.kind) && t.text !== "AND" && t.text !== "OR" ? { ...t, text: t.text.toLowerCase() } : t));
  // the query being written: after the last ; or & outside brackets
  let begin = 0;
  let depth = 0;
  all.forEach((t, k) => {
    if (t.kind !== "punct") return;
    if (t.text === "{" || t.text === "(") depth++;
    else if (t.text === "}" || t.text === ")") depth = Math.max(0, depth - 1);
    else if ((t.text === ";" || t.text === "&") && !depth) begin = k + 1;
  });
  const prior = all.slice(begin);
  const prev = prior.at(-1);
  const prev2 = prior.at(-2);
  // the source of the innermost pipeline, and the bracket the caret is inside
  let source: string | undefined;
  const stack: { filter: boolean; call: boolean; at: number }[] = [];
  let closedCall = false;
  prior.forEach((t, k) => {
    if (t.kind === "source") source = t.text;
    if (t.kind !== "punct") return;
    const p = prior[k - 1];
    if (t.text === "{" || t.text === "(") stack.push({ filter: t.text === "{" || p?.kind === "source", call: p?.kind === "fn" || p?.kind === "stage", at: k });
    if (t.text === "}" || t.text === ")") closedCall = stack.pop()?.call ?? false;
  });
  const top = stack.at(-1);
  const ctx = (kind: CompletionContext["kind"], extra: Partial<CompletionContext> = {}): CompletionContext => ({ from, to: caret, kind, source, prefix, ...(top ? { nested: true } : {}), ...extra });
  if (top?.filter) {
    if (prev?.kind === "op" && prev.text !== "-" && !prev.text.endsWith("*")) return ctx("value", { field: prev2?.text });
    if (!typing && (prev?.kind === "field" || prev?.kind === "custom")) return ctx("op", { field: prev.text });
    return ctx("field");
  }
  if (prev?.text === "(" && top?.call) return prev2?.kind === "fn" ? ctx("arg", { fn: prev2.text }) : ctx("none");
  if (!prev || prev.text === "(" || ["*", "/", "+"].includes(prev.text)) return ctx("source", { whole: !prev && !begin && q.slice(caret).trim() === "" });
  // this pipeline (inside the innermost parentheses), and its part after the last pipe
  const group = prior.slice(top ? top.at + 1 : 0);
  let pipe = -1;
  group.forEach((t, k) => {
    if (t.text === "|" && t.kind === "punct") pipe = k;
  });
  const seg = group.slice(pipe + 1);
  if (prev.text === "|") {
    const fn = group.find((t) => t.kind === "fn")?.text;
    const read = group.some((t) => t.kind === "stage" && EXTRACTS.test(t.text));
    const rated = group.some((t) => t.kind === "stage" && t.text === "rate");
    const gives = fn ?? { histogram: "histogram", counter: "count", updown: "" }[READY[group.findLast((t) => t.kind === "source")?.text ?? ""] ?? "updown"];
    return ctx("stage", { input: gives === "histogram" && !read ? "histogram" : (gives === "count" || gives === "sum") && !rated ? "counter" : "series" });
  }
  const comparing = seg[0]?.kind === "stage" && seg[0].text === "compare";
  if (comparing && (prev.text === "compare" || prev.text === ",")) return ctx("duration", { stage: "compare" });
  if (prev.text === "as" && prev.kind === "keyword") return ctx("none"); // a name in quotes comes next
  if (prev.text === "rollup") return ctx("fn");
  if (prev.text === "metric") return ctx("metric");
  if (prev.text === "by" || prev.text === "without" || (prev.text === "," && prior.some((t) => t.text === "by" || t.text === "without"))) return ctx("label");
  if (prev.text === "to") return ctx("unit");
  if (prev.text === "over" || prev.text === "offset" || prev.text === "per") return ctx("duration");
  if (prev.kind === "fn" && prev.text !== "count") return ctx("none"); // its (field) comes next
  if (prev.kind === "stage" && ["top", "bottom", "fill", "quantile"].includes(prev.text)) return ctx("none"); // a number comes next
  const used = seg.filter((t) => t.kind === "keyword").map((t) => t.text);
  if (comparing || used.includes("as")) return ctx("keyword", { after: "end", used });
  const after = prev.text === ")" && !closedCall ? "group" : pipe >= 0 ? "stage" : used.includes("rollup") ? "rollup" : prev.text === "}" ? "filter" : "source";
  return ctx("keyword", { after, used, stage: pipe >= 0 ? seg.find((t) => t.kind === "stage")?.text : undefined });
}

const boundary = (s: string, i: number) => i === 0 || /[\s_.\-/:@({|]/.test(s[i - 1]!);

/**
 * Matches what was typed against a label the way editors do (VS Code's
 * suggestion filter, CodeMirror's FuzzyMatcher): the letters in order, best
 * when they are the start, then a whole run at a word start, then a run
 * anywhere, then spread over word starts ("hsc" finds http_status_class).
 * Returns the matched indexes for highlighting, or null.
 */
export function fuzzy(label: string, typed: string): { score: number; match: number[] } | null {
  if (!typed) return { score: 0, match: [] };
  const l = label.toLowerCase();
  const p = typed.toLowerCase();
  // a run: the earliest at a word start, else the earliest
  let at = -1;
  for (let i = l.indexOf(p); i >= 0; i = l.indexOf(p, i + 1)) {
    if (at < 0) at = i;
    if (boundary(l, i)) {
      at = i;
      break;
    }
  }
  if (at >= 0) {
    const base = at === 0 ? 1000 : boundary(l, at) ? 700 : 500;
    return { score: base - at - (l.length - p.length) * 0.5 + (label.startsWith(typed) ? 5 : 0), match: Array.from({ length: p.length }, (_, k) => at + k) };
  }
  // spread out: the first letter starts a word; later ones prefer word starts
  const walk = (preferStarts: boolean): number[] | null => {
    const out: number[] = [];
    let i = 0;
    for (const ch of p) {
      let j = -1;
      if (preferStarts || out.length === 0) {
        for (let k = i; k < l.length && j < 0; k++) if (l[k] === ch && boundary(l, k)) j = k;
      }
      if (j < 0 && out.length > 0) j = l.indexOf(ch, i);
      if (j < 0) return null;
      out.push(j);
      i = j + 1;
    }
    return out;
  };
  const match = walk(true) ?? walk(false);
  if (!match) return null;
  let score = 300 - (l.length - p.length) * 0.5;
  match.forEach((m, k) => {
    if (boundary(l, m)) score += 20;
    if (k > 0) score += m === match[k - 1]! + 1 ? 10 : -(m - match[k - 1]! - 1);
  });
  return { score, match };
}

/** A rollup's signature, what it does, and an example. */
const ROLLUP_HELP: Record<string, [string, string, string]> = {
  count: ["count", "Events per step: requests, lines. It takes no field.", "http rollup count by http_status_class | rate"],
  sum: ["sum(field)", "Adds a number field up per step.", "http rollup sum(tx_bytes) by service"],
  avg: ["avg(field)", "A number field's mean per step.", "http rollup avg(total_duration)"],
  min: ["min(field)", "A number field's smallest value per step.", "http rollup min(total_duration)"],
  max: ["max(field)", "A number field's largest value per step.", "http rollup max(total_duration)"],
  first: ["first(field)", "The first value of each step.", "http rollup first(http_status)"],
  last: ["last(field)", "The last value of each step.", "http rollup last(http_status)"],
  count_distinct: ["count_distinct(field)", "How many different values a field took per step. Any field.", "http rollup count_distinct(src_ip)"],
  histogram: ["histogram(field)", "A number field's distribution per step. It draws as a heatmap; a stage such as | p95 reads a percentile from it.", "http rollup histogram(total_duration) | p95"],
};

/** A stage's signature and example, and what picking it types when that is not just its name. */
const STAGE_HELP: Record<string, { sig?: string; ex?: string; insert?: string; caret?: number }> = {
  sum: { sig: "sum [by | without labels]", ex: "metric memory | sum by service" },
  avg: { sig: "avg [by | without labels]", ex: "metric cpu | avg by service" },
  min: { sig: "min [by | without labels]", ex: "metric memory | min by service" },
  max: { sig: "max [by | without labels]", ex: "metric memory | max by service" },
  merge: { sig: "merge [by | without labels]", ex: "http rollup histogram(total_duration) by service, method | merge by service | p95" },
  p50: { ex: "http rollup histogram(total_duration) | p50" },
  p75: { ex: "http rollup histogram(total_duration) | p75" },
  p90: { ex: "http rollup histogram(total_duration) | p90" },
  p95: { ex: "http rollup histogram(total_duration) | p95" },
  p99: { ex: "http rollup histogram(total_duration) | p99" },
  quantile: { sig: "quantile(q)", ex: "http rollup histogram(total_duration) | quantile(0.999)", insert: "quantile()", caret: 9 },
  count: { ex: "http rollup histogram(total_duration) | count" },
  count_series: { ex: "http rollup count by service | count_series" },
  rate: { sig: "rate [per duration]", ex: "http rollup count | rate per 1min" },
  cumsum: { ex: "http rollup count | cumsum" },
  to: { sig: "to unit", ex: "metric memory | to GiB", insert: "to " },
  top: { sig: "top N", ex: "http rollup count by path | top 5", insert: "top " },
  bottom: { sig: "bottom N", ex: "http rollup count by path | bottom 5", insert: "bottom " },
  compare: { sig: "compare duration, duration", ex: "metric memory | sum | compare 1d", insert: "compare " },
  fill: { sig: "fill n", ex: "logs{level=error} rollup count | fill 0", insert: "fill " },
};

/** The stages that fit what flows into the pipe, best first; the rest follow in the schema's order. */
const STAGE_ORDER: Record<NonNullable<CompletionContext["input"]>, string[]> = {
  histogram: ["p95", "p99", "p50", "p90", "p75", "quantile", "merge", "avg", "max", "count"],
  counter: ["rate", "sum", "top", "compare", "cumsum", "fill"],
  series: ["sum", "avg", "max", "min", "top", "compare", "to"],
};

const OP_HELP: [string, string, string, boolean][] = [
  // operator, meaning, example value, numbers only
  ["=", "Equals; * is a wildcard", "=GET", false],
  ["!=", "Does not equal", "!=worker", false],
  [">=", "At least", ">=500", true],
  [">", "More than", ">2s", true],
  ["<=", "At most", "<=299", true],
  ["<", "Less than", "<100ms", true],
  [":", "Contains", ":/checkout", false],
  [":~", "Contains, ignoring case", ':~"timeout"', false],
  ["=~", "Equals, ignoring case", "=~*bot*", false],
  ["!~", "Does not equal, ignoring case", "!~get", false],
  ["=*", "Has a value", "=*", false],
  ["!=*", "Has no value", "!=*", false],
];

const KEYWORD_HELP: Record<string, [string, string, string]> = {
  "{": ["source{field=value …}", "Filter: keep the events whose fields match. Terms side by side all have to match; OR joins alternatives.", "http{http_status>=500 method=GET}"],
  rollup: ["rollup fn(field) [by labels] [over window]", "Turns events into one value per step: a count, a sum, a histogram.", "http rollup count by http_status_class"],
  by: ["by label, label", "One series per value of these labels.", "http rollup count by service, method"],
  without: ["without label, label", "Combines series across these labels and keeps the rest.", "http rollup count by service, method | sum without method"],
  over: ["over duration", "Each point covers this long: a moving window that smooths spikes.", "http rollup count over 5min | rate"],
  offset: ["offset duration", "Reads the same query this much earlier, to compare with.", "(http rollup count) / (http rollup count offset 1d)"],
  per: ["rate per duration", "The rate per this period instead of per second.", "http rollup count | rate per 1h"],
  "|": ["query | stage", "Pipes the result into a stage: a percentile, a rate, a sum across series, a unit.", "http rollup histogram(total_duration) | p95"],
  ";": ["query ; query", "Another graph under this one, on the same time axis with its own unit: CPU over memory.", "metric cpu | sum ; metric memory | sum"],
  "&": ["query & query", "Another line in this graph. It needs the same kind of unit; use ; for a different one.", "metric memory | max & metric memory_limit | max"],
  as: ['query as "Name"', "Names the graph, or its line when a graph has several.", 'metric memory | sum as "Memory"'],
  "/": ["(query) / (query)", "Divides one query by another, point by point: a share, a comparison.", "((http{http_status>=500} rollup count) / (http rollup count)) | to %"],
};

/** A ready name as a suggestion. */
export const readyItem = (x: NonNullable<QlSchema["ready"]>[number]): Completion => ({
  label: x.name,
  kind: "metric",
  group: x.group,
  detail: x.doc,
  insert: x.insert,
  signature: `${x.name}{filter} by label | stage`,
  doc: x.doc,
  example: x.example,
});

/** Suggestions for a context: everything that fits when nothing is typed, else what the typed letters match, best first. */
export function complete(c: CompletionContext, schema: QlSchema | undefined, opts: CompleteOptions = {}): Completion[] {
  const src = schema?.sources?.find((s) => s.name === c.source);
  const named = schema?.ready?.find((x) => x.name === c.source);
  const fields = (src ?? named)?.fields ?? [];
  const fieldOf = (name?: string) => fields.find((x) => x.name === name);
  const fieldItem = (f: Field): Completion => ({
    label: f.name,
    kind: "field",
    detail: [f.unit, f.doc].filter(Boolean).join(" · "),
    insert: f.name,
    signature: [f.name, f.numeric ? "number" : f.label ? "label" : "text", f.unit].filter(Boolean).join(" · "),
    doc: [f.doc, f.alias ? `The same as ${f.alias}.` : ""].filter(Boolean).join(" "),
    example: src ?? named ? `${c.source}{${f.name}${f.numeric ? (f.unit === "ms" ? ">1s" : ">=500") : `=${f.values?.[0] ?? "…"}`}}` : undefined,
  });
  const metricLabels = () => METRIC_LABELS.map(([label, doc, example]): Completion => ({ label, kind: "field", detail: doc, insert: label, signature: `${label} · label`, doc, example }));
  const kw = (label: string, insert = `${label} `, caret?: number): Completion => {
    const h = KEYWORD_HELP[label];
    return { label, kind: "keyword", insert, caret, detail: h?.[1], signature: h?.[0], doc: h?.[1], example: h?.[2] };
  };
  const custom: Completion = { label: "@", kind: "field", detail: "Your app's own field: @key", insert: "@", signature: "@key", doc: "A field your app logs itself, by its key. Dots reach into nested ones.", example: "logs{@user.id=42}" };
  let items: Completion[] = [];
  switch (c.kind) {
    case "source": {
      const exampleOf = (name: string) => schema?.examples?.find((e) => e.query.startsWith(name) || e.query.includes(`(${name}`))?.query;
      items = (schema?.sources ?? []).map((s) => ({
        label: s.name,
        kind: "source" as const,
        detail: s.doc,
        insert: s.name === "metric" ? "metric " : s.name,
        signature: s.name === "metric" ? "metric name{filter} | stage" : s.rollups ? `${s.name}{filter} rollup fn(field) by label | stage` : `${s.name}{filter}`,
        doc: s.doc,
        example: exampleOf(s.name),
      }));
      if (!items.length) items = SOURCES.map((s) => ({ label: s, kind: "source" as const, insert: s }));
      items = [...(schema?.ready ?? []).map(readyItem), ...items.map((it) => ({ ...it, group: "Sources" }))];
      if (c.whole) {
        const recent = (opts.history ?? []).slice(0, opts.recentMax ?? 5).map((h): Completion => ({ label: h, kind: "recent", insert: h, whole: true, group: "Recent", signature: h, doc: "A query you ran before." }));
        const examples = (schema?.examples ?? []).filter((e) => !recent.some((r) => r.label === e.query)).map((e): Completion => ({ label: e.query, kind: "example", detail: e.title, insert: e.query, whole: true, group: "Examples", signature: e.query, doc: e.title }));
        items = [...recent, ...items, ...examples];
      }
      break;
    }
    case "stage": {
      const order = STAGE_ORDER[c.input ?? "series"];
      const rank = (n: string) => (order.includes(n) ? order.indexOf(n) : order.length);
      // compare stands with the stages in the text, but works on the whole graph
      const compare = c.nested ? [] : (schema?.combine ?? []).filter((s) => s.name === "compare");
      items = [...(schema?.stages ?? []), ...compare]
        .map((s): Completion => {
          const h = STAGE_HELP[s.name];
          return { label: s.name, kind: "stage", detail: s.doc, insert: h?.insert ?? s.name, caret: h?.caret, signature: h?.sig ?? s.name, doc: s.doc, example: h?.ex };
        })
        .map((it, i) => ({ it, i }))
        .sort((a, b) => rank(a.it.label) - rank(b.it.label) || a.i - b.i)
        .map((x) => x.it);
      break;
    }
    case "fn":
      items = (schema?.rollups ?? []).map((r) => {
        const h = ROLLUP_HELP[r];
        const call = r !== "count";
        return { label: r, kind: "fn" as const, detail: h?.[1], insert: call ? `${r}()` : r, caret: call ? r.length + 1 : undefined, signature: h?.[0] ?? (call ? `${r}(field)` : r), doc: h?.[1], example: h?.[2] };
      });
      break;
    case "arg":
      items = fields.filter((f) => f.numeric || c.fn === "count_distinct").map(fieldItem);
      if (src?.custom) items.push(custom);
      break;
    case "field":
      items = c.source === "metric" ? metricLabels() : fields.map(fieldItem);
      if (src?.custom) items.push(custom);
      // a source's options (http{include_previews}, D310): a bare word beside the terms
      for (const o of src?.options ?? []) items.push({ label: o.name, kind: "keyword", insert: `${o.name} `, detail: o.doc, signature: `${src!.name}{${o.name} …}`, doc: o.doc, example: o.example });
      if (c.source !== "metric") items.push({ label: "OR", kind: "keyword", insert: "OR ", detail: "Either side may match", signature: "term OR term", doc: "Either side may match. Terms side by side all have to match.", example: "logs{level=error OR level=fatal}" });
      break;
    case "op": {
      const f = fieldOf(c.field);
      const severities = c.field === "level";
      items = OP_HELP.filter(([, , , numbers]) => !numbers || !f || f.numeric || severities).map(([op, doc, ex]) => ({ label: op, kind: "op" as const, detail: doc, insert: op, signature: `${c.field ?? "field"}${op}${op.endsWith("*") ? "" : "value"}`, doc, example: `${c.source ?? "http"}{${c.field ?? "field"}${ex}}` }));
      break;
    }
    case "label":
      items = fields.filter((f) => f.label).map(fieldItem);
      if (c.source === "metric" || !(src ?? named)) items = metricLabels();
      break;
    case "value": {
      const f = fieldOf(c.field);
      const fixed = c.field === "service" ? (opts.services ?? []) : (f?.values ?? []);
      const seen = (opts.values?.[c.field ?? ""] ?? []).filter((v) => !fixed.includes(v));
      const samples = fixed.length + seen.length > 0 || !f?.numeric ? [] : f.unit === "ms" ? ["100ms", "500ms", "1s", "2s"] : f.unit === "B" ? ["1kB", "1MB"] : /status/.test(f.name) ? ["200", "400", "404", "500"] : [];
      const value = (v: string, detail?: string): Completion => ({ label: v || '""', kind: "value", detail, insert: quoteValue(v) });
      items = [...fixed.map((v) => value(v)), ...seen.map((v) => value(v, "seen in the last hour")), ...samples.map((v) => value(v, "for example"))];
      break;
    }
    case "metric":
      items = (schema?.metrics ?? []).map((m) => ({ label: m.name, kind: "metric" as const, detail: [m.kind, m.unit, m.doc].filter(Boolean).join(" · "), insert: m.name, signature: ["metric " + m.name, m.kind, m.unit].filter(Boolean).join(" · "), doc: [m.doc, m.alias ? `The same data as ${m.alias}.` : ""].filter(Boolean).join(" "), example: `metric ${m.name} | ${m.kind === "counter" ? "rate" : "avg by service"}` }));
      break;
    case "unit":
      items = (schema?.units ?? ["ms", "s", "min", "h", "%", "KiB", "MiB", "GiB"]).map((u) => ({ label: u, kind: "unit" as const, insert: u }));
      break;
    case "duration":
      items = (c.stage === "compare" ? COMPARES : DURATIONS).map((d) => ({ label: d, kind: "duration" as const, insert: d }));
      break;
    case "keyword": {
      const used = c.used ?? [];
      const names =
        named && (c.after === "source" || c.after === "filter" || c.after === "rollup")
          ? [...(c.after === "source" && !used.length ? ["{"] : []), ...["by", "over", "offset", ...(named.rollups.length && !used.length ? ["rollup"] : []), "|"].filter((k) => !used.includes(k))]
          : c.after === "end"
          ? used.includes("as") ? [] : ["as"]
          : c.after === "group"
          ? ["|", "/"]
          : c.after === "stage"
            ? [...(/^(sum|avg|min|max|merge)$/.test(c.stage ?? "") && !used.includes("by") && !used.includes("without") ? ["by", "without"] : []), ...(c.stage === "rate" && !used.includes("per") ? ["per"] : []), "|"]
            : c.after === "rollup"
              ? ["by", "over", "offset", "|"].filter((k) => !used.includes(k))
              : [...(c.after === "source" && (src?.fields?.length || c.source === "metric" || !src) ? ["{"] : []), ...(c.source !== "metric" && (!src || src.rollups) ? ["rollup"] : []), ...(!src || src.rollups ? ["|"] : [])];
      if (!c.nested) names.push(...(c.after === "end" ? [";", "&"] : c.after === "source" && c.source !== "metric" ? [] : ["as", ";", "&"]));
      items = names.map((k) => (k === "{" ? kw(k, "{}", 1) : k === "as" ? kw(k, 'as ""', 4) : kw(k)));
      break;
    }
  }
  const p = c.prefix.replace(/^@/, c.kind === "field" || c.kind === "arg" ? "@" : "");
  if (!p) return items;
  const scored: { it: Completion; score: number; i: number }[] = [];
  items.forEach((it, i) => {
    if (it.label === p) return; // already typed
    // a whole query matches as a run only: its letters are in nearly every query
    const at = it.whole ? it.label.toLowerCase().indexOf(p.toLowerCase()) : -1;
    const m = it.whole ? (at < 0 ? null : { score: (at === 0 ? 400 : 200) - i, match: Array.from({ length: p.length }, (_, k) => at + k) }) : fuzzy(it.label, p);
    if (m) scored.push({ it: { ...it, match: m.match }, score: m.score, i });
  });
  return scored.sort((a, b) => b.score - a.score || a.i - b.i).map((x) => x.it);
}

/** Applies a completion: the new query and caret. */
export function applyCompletion(q: string, c: CompletionContext, item: Completion): { query: string; caret: number } {
  if (item.whole) return { query: item.insert, caret: item.insert.length };
  // a call whose parentheses are already there (editing its name) keeps them
  const insert = item.caret != null && q.slice(c.to).startsWith("(") ? item.insert.slice(0, item.caret - 1) : item.insert;
  const query = q.slice(0, c.from) + insert + q.slice(c.to);
  return { query, caret: c.from + (insert === item.insert ? (item.caret ?? insert.length) : insert.length) };
}

/**
 * The rest of a suggestion, shown in grey after the caret (Tab takes it): only
 * when it continues what is typed, letter for letter, and nothing else is
 * left on the line.
 */
export function ghostOf(q: string, c: CompletionContext, item: Completion | undefined): string {
  if (!item || !c.prefix || !item.insert.startsWith(c.prefix) || !/^[^\S\n]*(\n|$)/.test(q.slice(c.to))) return "";
  return item.insert.slice(c.prefix.length);
}

/**
 * The parts of `next` that `prev` did not have, as [start, end) ranges:
 * token by token, by their longest common subsequence. What a rewrite added.
 */
export function addedRanges(prev: string, next: string): [number, number][] {
  const words = (q: string) => tokenize(q).filter((t) => t.kind !== "space");
  const a = words(prev);
  const b = words(next);
  // lcs[i][j]: the longest common subsequence of a[i..] and b[j..]
  const lcs = Array.from({ length: a.length + 1 }, () => new Array<number>(b.length + 1).fill(0));
  for (let i = a.length - 1; i >= 0; i--) for (let j = b.length - 1; j >= 0; j--) lcs[i]![j] = a[i]!.text === b[j]!.text ? lcs[i + 1]![j + 1]! + 1 : Math.max(lcs[i + 1]![j]!, lcs[i]![j + 1]!);
  const out: [number, number][] = [];
  let i = 0;
  let j = 0;
  while (j < b.length) {
    if (i < a.length && a[i]!.text === b[j]!.text) {
      i++;
      j++;
    } else if (i < a.length && lcs[i + 1]![j]! >= lcs[i]![j + 1]!) {
      i++; // prev had it, next does not
    } else {
      const t = b[j++]!;
      const lastRange = out.at(-1);
      // neighbours with only space between them read as one change
      if (lastRange && next.slice(lastRange[1], t.start).trim() === "") lastRange[1] = t.end;
      else out.push([t.start, t.end]);
    }
  }
  return out;
}

// ---- chips ----

export interface Chip {
  title: string;
  query: string;
}

const STARTS_QUERY = new RegExp(`^(?:\\(|--|(?:${[...SOURCES, ...Object.keys(READY)].join("|")})\\b)`);

/**
 * Reads ui.query.chips: "Title: query; Title: query". A query may hold a ;
 * itself (metric cpu ; metric memory): a piece that is a query with no title
 * before it belongs to the chip it follows.
 */
export function parseChips(spec: string): Chip[] {
  const out: Chip[] = [];
  for (const raw of spec.split(";")) {
    const part = raw.trim();
    const k = part.indexOf(":");
    const query = part.slice(k + 1).trim();
    const last = out.at(-1);
    if (last && STARTS_QUERY.test(part) && (k < 0 || !STARTS_QUERY.test(query))) last.query += ` ; ${part}`;
    else if (k > 0 && query) out.push({ title: part.slice(0, k).trim(), query });
  }
  return out;
}

/** Splits a step in ms into the "30s" / "5min" / "1h" form the status line shows. */
export function fmtStep(ms: number): string {
  if (ms % 86_400_000 === 0) return `${ms / 86_400_000}d`;
  if (ms % 3_600_000 === 0) return `${ms / 3_600_000}h`;
  if (ms % 60_000 === 0) return `${ms / 60_000}min`;
  if (ms % 1000 === 0) return `${ms / 1000}s`;
  return `${ms}ms`;
}

/** The view the first graph of a query likely wants, read from its text (rows, heatmap or line). */
// shortcut: guesses from the text instead of asking the server for the result kind; the dashboard save still validates it.
export function guessViz(text: string): "rows" | "heatmap" | "line" {
  const q = splitParts(text)[0]?.text ?? "";
  const named = READY[tokenize(q).find((t) => t.kind === "source")?.text.toLowerCase() ?? ""];
  if (named) return named === "histogram" && !/\||\brollup\b/.test(q) ? "heatmap" : "line";
  if (!/\brollup\b|\bmetric\s/.test(q)) return "rows";
  if (/\bhistogram\s*\(/.test(q) && !/\|\s*(p\d+|avg|count|sum|min|max|quantile)\b/.test(q)) return "heatmap";
  return "line";
}
