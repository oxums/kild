// Waterfall layout (Jaeger / Honeycomb style): spans become rows in tree
// order, each indented by its depth under its parent, with its bar placed on
// the trace's shared time axis as fractions of the trace's duration. Spans
// whose parent is missing (not sent yet, dropped, or in another project) are
// shown as extra roots and flagged, never lost. In the trace of a workflow's
// run, stretches in which nothing worked (a sleep of three days) are drawn
// short, as in the run's own timeline.
import { scaleOf, type Scale } from "@/workflows/logic";
import type { Span } from "./types";

export interface Row {
  span: Span;
  depth: number;
  /** Direct children. */
  children: number;
  /** Every span under it. */
  descendants: number;
  /** Has a parent id that isn't in the trace. */
  orphan: boolean;
  /** Bar start and width as fractions of the trace (0..1). */
  left: number;
  width: number;
  /** Index into the trace's service list (colour). */
  service: number;
}

export interface Waterfall {
  rows: Row[];
  startUs: number;
  durationUs: number;
  /** Services in order of first appearance. */
  services: string[];
  errors: number;
  /** A time in µs as a fraction of the axis, and its shortened stretches (their ms is in µs). */
  scale: Scale;
}

/** What a step of a workflow is: run is code, the others are what Kild does for it. */
export const stepKind = (s: Span) => s.attributes?.["kild.workflow.step.kind"];
/** Time that passes in a run without any work. */
export const isPause = (s: Span) => ["sleep", "wait", "call", "turn"].includes(stepKind(s) ?? "");

/** run: how to draw the trace of a workflow's run: what goes on in it lasts until nowUs, and a pause takes at most idle (0 to 1) of the width. */
export function buildWaterfall(all: Span[], run?: { nowUs: number; idle: number }): Waterfall {
  if (!all.length) return { rows: [], startUs: 0, durationUs: 0, services: [], errors: 0, scale: { at: () => 0, cuts: [] } };
  const spans = run ? all.map((s) => (s.running ? { ...s, durationUs: Math.max(s.durationUs, run.nowUs - s.startUs) } : s)) : all;
  let start = Infinity;
  let end = -Infinity;
  for (const s of spans) {
    start = Math.min(start, s.startUs);
    end = Math.max(end, s.startUs + Math.max(0, s.durationUs));
  }
  const total = Math.max(1, end - start);
  const byId = new Map(spans.map((s) => [s.spanId, s]));
  const kids = new Map<string, Span[]>();
  const roots: Span[] = [];
  for (const s of spans) {
    const parent = s.parentSpanId && s.parentSpanId !== s.spanId ? byId.get(s.parentSpanId) : undefined;
    if (parent) {
      const l = kids.get(parent.spanId);
      if (l) l.push(s);
      else kids.set(parent.spanId, [s]);
    } else roots.push(s);
  }
  const byStart = (a: Span, b: Span) => a.startUs - b.startUs || a.name.localeCompare(b.name);
  roots.sort(byStart);
  for (const l of kids.values()) l.sort(byStart);

  // Work is what the app did: no pause, not the run itself, and no step that has its tries under it.
  const work = (s: Span) => !s.attributes?.["kild.workflow.name"] || !!s.attributes["kild.workflow.attempt"] || (!!stepKind(s) && !isPause(s) && !kids.has(s.spanId));
  const scale: Scale = run ? scaleOf(start, end, spans.filter(work).map((s) => [s.startUs, s.startUs + s.durationUs]), run.idle) : { at: (us) => (us - start) / total, cuts: [] };

  const services: string[] = [];
  const serviceIx = new Map<string, number>();
  const rows: Row[] = [];
  const seen = new Set<string>();
  const walk = (s: Span, depth: number): number => {
    if (seen.has(s.spanId)) return 0; // a cycle in bad data: show each span once
    seen.add(s.spanId);
    let ix = serviceIx.get(s.service);
    if (ix === undefined) {
      ix = services.length;
      services.push(s.service);
      serviceIx.set(s.service, ix);
    }
    const left = scale.at(s.startUs);
    const row: Row = {
      span: s,
      depth,
      children: kids.get(s.spanId)?.length ?? 0,
      descendants: 0,
      orphan: !!s.parentSpanId && !byId.has(s.parentSpanId),
      left,
      width: scale.at(s.startUs + Math.max(0, s.durationUs)) - left,
      service: ix,
    };
    rows.push(row);
    let n = 0;
    for (const c of kids.get(s.spanId) ?? []) n += 1 + walk(c, depth + 1);
    row.descendants = n;
    return n;
  };
  for (const r of roots) walk(r, 0);
  // Spans only reachable through a cycle: append them as roots so nothing is hidden.
  for (const s of [...spans].sort(byStart)) if (!seen.has(s.spanId)) walk(s, 0);
  return { rows, startUs: start, durationUs: total, services, errors: spans.filter((s) => s.error).length, scale };
}

/** The rows left once collapsed spans hide their subtrees. */
export function visibleRows(rows: Row[], collapsed: ReadonlySet<string>): Row[] {
  const out: Row[] = [];
  let hideBelow = Infinity;
  for (const r of rows) {
    if (r.depth > hideBelow) continue;
    hideBelow = Infinity;
    out.push(r);
    if (collapsed.has(r.span.spanId) && r.children) hideBelow = r.depth;
  }
  return out;
}

/** The parent row of `i` in a visible list (the nearest row above with a smaller depth). */
export function parentIndex(rows: Row[], i: number): number {
  const d = rows[i]?.depth ?? 0;
  for (let j = i - 1; j >= 0; j--) if (rows[j]!.depth < d) return j;
  return -1;
}

/** Microseconds → "850µs", "12.3ms", "1.24s", "2m 5s", "3h 5m", "3d 4h". */
export function fmtUs(us: number): string {
  if (!Number.isFinite(us)) return "–";
  if (us < 1000) return `${Math.round(us)}µs`;
  const ms = us / 1000;
  if (ms < 10) return `${ms.toFixed(2)}ms`;
  if (ms < 1000) return `${ms < 100 ? ms.toFixed(1) : Math.round(ms)}ms`;
  const s = ms / 1000;
  if (s < 60) return `${s < 10 ? s.toFixed(2) : s.toFixed(1)}s`;
  const pair = (n: number, of: number, big: string, small: string) => `${Math.floor(n / of)}${big}${n % of || small === "s" ? ` ${n % of}${small}` : ""}`;
  const [sec, min, h] = [Math.round(s), Math.round(s / 60), Math.round(s / 3600)];
  return sec < 3600 ? pair(sec, 60, "m", "s") : min < 1440 ? pair(min, 60, "h", "m") : pair(h, 24, "d", "h");
}

/** Evenly spaced "nice" tick values in µs from 0 to total (about `count` of them). */
export function ticks(totalUs: number, count = 5): number[] {
  if (totalUs <= 0) return [0];
  const raw = totalUs / count;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = ([1, 2, 2.5, 5, 10].map((m) => m * mag).find((s) => s >= raw) ?? 10 * mag);
  const out: number[] = [];
  for (let t = 0; t <= totalUs + 1e-9; t += step) out.push(t);
  return out;
}

/** Self time: the part of a span not covered by its direct children. */
export function selfTimeUs(span: Span, children: Span[]): number {
  const a = span.startUs;
  const b = span.startUs + span.durationUs;
  const iv = children.map((c) => [Math.max(a, c.startUs), Math.min(b, c.startUs + c.durationUs)] as const).filter(([x, y]) => y > x).sort((x, y) => x[0] - y[0]);
  let covered = 0;
  let cur = -Infinity;
  let curEnd = -Infinity;
  for (const [x, y] of iv) {
    if (x > curEnd) {
      if (curEnd > cur) covered += curEnd - cur;
      cur = x;
      curEnd = y;
    } else curEnd = Math.max(curEnd, y);
  }
  if (curEnd > cur) covered += curEnd - cur;
  return Math.max(0, span.durationUs - covered);
}

/** Ranges the search offers, with their length in ms. */
export const TRACE_RANGES = { "15m": 9e5, "1h": 36e5, "6h": 216e5, "24h": 864e5, "7d": 6048e5 } as const;
export type TraceRange = keyof typeof TRACE_RANGES;
export const isTraceRange = (v: unknown): v is TraceRange => typeof v === "string" && v in TRACE_RANGES;

/** Keys the span filter takes (core/telemetry/query MatchSpan), then common OpenTelemetry attributes. */
const SPAN_KEYS = ["name=", "kind=", "status=", "service=", "@http.route=", "@http.request.method=", "@http.response.status_code=", "@url.path=", "@db.system=", "@db.statement=", "@rpc.method=", "@messaging.system="];
const SPAN_VALUES: Record<string, readonly string[]> = { kind: ["server", "client", "internal", "producer", "consumer"], status: ["error", "ok"] };

/**
 * A value as the log and trace filter reads it back (core/telemetry/query,
 * quote): \" is a quote, and backslashes count only before one or at the end.
 * A ~ in front would make = the operator =~.
 */
export const filterValue = (v: string) => (/^[^\s"()~][^\s"()]*$/.test(v) ? v : `"${v.replace(/(\\*)("|$)/g, (_, back: string, q: string) => back + back + (q && '\\"'))}"`);

/**
 * Completions for the trace filter's last term: a key, or a value for kind=, status=, name= and
 * service= (from the traces on screen). Each is the whole query with that term completed.
 */
export function traceQuerySuggestions(q: string, seen: { names: readonly string[]; services: readonly string[] }): string[] {
  const last = /\S*$/.exec(q)![0];
  const neg = last.startsWith("-") ? "-" : "";
  const head = q.slice(0, q.length - last.length) + neg;
  const term = last.slice(neg.length);
  const eq = term.indexOf("=");
  const key = term.slice(0, eq);
  const opts =
    eq < 0
      ? SPAN_KEYS
      : [...new Set(key === "name" ? seen.names : key === "service" ? seen.services : (SPAN_VALUES[key] ?? []))].filter(Boolean).map((v) => `${key}=${filterValue(v)}`);
  const t = term.toLowerCase();
  return opts.filter((o) => o.toLowerCase().startsWith(t) && o.toLowerCase() !== t).map((o) => head + o);
}
