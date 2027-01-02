// Dashboard helpers: ranges, value formatting per unit, panel colours, and
// series → uPlot's aligned columns.
import { graphTexts, splitParts } from "@/explorer/lang";
import { bytes, cores, rate } from "@/lib/format";
import { fmtUs } from "@/traces/logic";
import { parsePalette } from "@/traces/settings";
import type { Series } from "@/traces/types";
import type { DashRange, Panel, PanelKind, Signal, Unit } from "./types";

export const RANGES: DashRange[] = ["5m", "15m", "1h", "6h", "24h", "7d", "30d"];
export const RANGE_MS: Record<DashRange, number> = { "5m": 3e5, "15m": 9e5, "1h": 36e5, "6h": 216e5, "24h": 864e5, "7d": 6048e5, "30d": 2592e6 };
export const isRange = (v: unknown): v is DashRange => typeof v === "string" && (RANGES as string[]).includes(v);

export const UNITS: Unit[] = ["none", "count", "percent", "bytes", "bps", "ms", "s", "cores"];
export const KINDS: PanelKind[] = ["line", "area", "bar", "stacked", "step", "indexed", "pie", "table", "stat", "logs", "traces", "heatmap", "histogram"];
/** Kinds that chart series over time (PanelChart). */
export const TIME_KINDS = ["line", "area", "bar", "stacked", "step", "indexed"] as const;
export type TimeKind = (typeof TIME_KINDS)[number];
export const isTimeKind = (k: string): k is TimeKind => (TIME_KINDS as readonly string[]).includes(k);

const compactNum = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });

export function fmtValue(v: number, unit: Unit | undefined): string {
  if (!Number.isFinite(v)) return "–";
  switch (unit) {
    case "percent":
      return `${v < 10 ? v.toFixed(1) : Math.round(v)}%`;
    case "bytes":
      return bytes(v, 1);
    case "bps":
      return rate(v);
    case "ms":
      return fmtUs(v * 1000);
    case "s":
      return fmtUs(v * 1e6);
    case "cores":
      return cores(v);
    case "count":
      return Math.abs(v) < 1000 ? String(Math.round(v)) : compactNum.format(v);
    default:
      return Math.abs(v) >= 1000 ? compactNum.format(v) : String(Number(v.toPrecision(3)));
  }
}

/** The kinds a panel can switch to in place (its context menu's "Show as"), keeping its query; [] when none. */
export function switchKinds(kind: PanelKind): PanelKind[] {
  if (kind === "logs" || kind === "traces") return [];
  if (kind === "heatmap" || kind === "histogram") return ["heatmap", "histogram", "stat"];
  return [...TIME_KINDS, "pie", "table", "stat"];
}

/** A panel shown another way, all its graphs alike. A query with several parts says per graph that one number for each is meant (the server refuses a lone "stat" there). */
export function showAs<P extends Pick<Panel, "kind" | "signal" | "query" | "views">>(p: P, kind: PanelKind): P & Pick<Panel, "views"> {
  const several = kind === "stat" && p.signal === "query" && splitParts(p.query).length > 1;
  return { ...p, kind, views: several ? graphTexts(p.query).map(() => "stat" as const) : undefined };
}

/** Which signals a panel kind may use (the server's NormalizeDashboard rules). */
export function signalsFor(kind: PanelKind): Signal[] {
  if (kind === "traces") return ["traces"];
  if (kind === "logs") return ["logs", "query"];
  if (kind === "heatmap" || kind === "histogram") return ["query"];
  return ["metrics", "logs", "traces", "query"];
}

/** How many lines get a colour of their own; seriesColor paints the rest grey. */
export const colorCount = (paletteSetting: string) => parsePalette(paletteSetting).filter((c) => c.name !== "red").length;

/** Colour of series `i` of a panel: its fixed colour for a single series, else the palette in order. */
export function seriesColor(paletteSetting: string, panelColor: string | undefined, i: number, count: number): string {
  const pal = parsePalette(paletteSetting);
  const fixed = pal.find((c) => c.name === panelColor);
  if (fixed && count === 1) return fixed.hex;
  // A coloured panel's first series keeps its colour; red stays for status; never wrap (extra series go grey).
  const auto = pal.filter((c) => c.name !== "red" && c !== fixed);
  const order = fixed ? [fixed, ...auto] : auto;
  return order[i]?.hex ?? "#8b8b90";
}

const CLASS_COLOR: Record<string, string> = { "1xx": "teal", "2xx": "green", "3xx": "blue", "4xx": "orange", "5xx": "red", other: "purple" };

/** The colour of an HTTP status class, the same in every chart: 5xx is red. Undefined when the palette has no colour of that name. */
export const classColor = (paletteSetting: string, cls: string) => parsePalette(paletteSetting).find((c) => c.name === CLASS_COLOR[cls])?.hex;

/** A result's time range and step: align() fills it, with 0 where a series has no point. */
export interface Grid {
  startMs: number;
  endMs: number;
  stepMs: number;
  /** What was before it is not known: a gap, not 0. */
  keptMs?: number;
}
// Most points a filled grid adds per series; past it the chart keeps the points it has.
const GRID_MAX = 5000;
const DURATION_UNITS = new Set(["ms", "s", "us", "µs", "ns"]);

/**
 * The grid to fill a result with, or null: counts, rates and shares are 0
 * where nothing happened; durations (p95 of nothing) keep their gap, and so
 * does the time whose data was deleted (the range starts before it).
 */
export function zeroGrid(r: Grid & { unit?: string; series: { points: [number, number][] }[]; warnings: { code: string }[] }, on: boolean): Grid | null {
  if (!on || DURATION_UNITS.has(r.unit ?? "")) return null;
  if (!r.warnings.some((w) => w.code === "W_RANGE_CLAMPED")) return r;
  return { ...r, keptMs: Math.min(...r.series.map((s) => s.points[0]?.[0] ?? Infinity)) };
}

/** Series of different timestamps → [times, ...one column per series] with nulls for gaps. */
export function align(series: { points: [number, number][] | null }[], grid?: Grid | null): [number[], ...(number | null)[][]] {
  const seen = new Set(series.flatMap((s) => (s.points ?? []).map((p) => p[0])));
  // every step of the range, laid on the points' own phase, so a time with no data is a point too
  if (grid && grid.stepMs > 0 && seen.size && (grid.endMs - grid.startMs) / grid.stepMs <= GRID_MAX) {
    const t0 = Math.min(...seen);
    for (let t = t0 - Math.floor((t0 - grid.startMs) / grid.stepMs) * grid.stepMs; t < grid.endMs; t += grid.stepMs) seen.add(t);
  }
  const times = [...seen].sort((a, b) => a - b);
  const ix = new Map(times.map((t, i) => [t, i]));
  const cols = series.map((s) => {
    const col: (number | null)[] = times.map((t) => (grid && t >= (grid.keptMs ?? 0) ? 0 : null));
    for (const [t, v] of s.points ?? []) col[ix.get(t)!] = v;
    return col;
  });
  return [times, ...cols];
}

/** A series' legend name: the group label value (service ids become names), else the metric name. */
export function seriesName(s: Series, groupBy: string | undefined, names: Record<string, string>): string {
  const v = groupBy ? s.labels?.[groupBy] : undefined;
  if (v) return names[v] ?? (groupBy === "replica" ? `replica ${Number(v) + 1}` : v);
  const lb = Object.entries(s.labels ?? {}).filter(([k]) => k !== "environment");
  return lb.length ? lb.map(([k, x]) => `${k}=${names[x] ?? x}`).join(" ") : s.name;
}

/** Buckets trace start times into counts (traces charts have no server count yet). */
export function bucketCounts(startsMs: number[], start: number, end: number, buckets = 60): [number, number][] {
  const step = Math.max(1, Math.ceil((end - start) / buckets));
  const out = new Map<number, number>();
  for (const t of startsMs) {
    if (t < start || t > end) continue;
    const b = start + Math.floor((t - start) / step) * step;
    out.set(b, (out.get(b) ?? 0) + 1);
  }
  return [...out].sort((a, b) => a[0] - b[0]);
}

export function newPanel(kind: PanelKind = "line"): Omit<Panel, "x" | "y"> {
  const id = `pnl_${Math.random().toString(36).slice(2, 10)}`;
  if (kind === "logs") return { id, title: "Recent errors", kind, signal: "logs", query: "level>=error", w: 6, h: 4 };
  if (kind === "traces") return { id, title: "Recent traces", kind, signal: "traces", query: "", w: 6, h: 4 };
  if (kind === "heatmap" || kind === "histogram") return { id, title: "Request latency", kind, signal: "query", query: "http rollup histogram(total_duration)", w: 6, h: 4 };
  if (kind === "stat") return { id, title: "Memory now", kind, signal: "metrics", query: "memory", aggregate: "sum", unit: "bytes", w: 3, h: 2 };
  return { id, title: "CPU by service", kind, signal: "metrics", query: "cpu", aggregate: "sum", groupBy: "service", unit: "cores", w: 6, h: 3 };
}

/**
 * Stacked columns for a stacked area chart: each series sits on the ones
 * before it (a gap counts as 0 once something is under it), with the uPlot
 * bands that fill between neighbours (https://leeoniya.github.io/uPlot/demos/stacked-series.html).
 */
export function stack(data: readonly ArrayLike<number | null | undefined>[]): { data: (number | null)[][]; bands: { series: [number, number] }[] } {
  const [times = [], ...cols] = data;
  const acc: (number | null)[] = Array.from({ length: times.length }, () => null);
  const out = cols.map((col) =>
    acc.map((_, i) => {
      const v = col[i];
      if (v == null && acc[i] == null) return null;
      return (acc[i] = (acc[i] ?? 0) + (v ?? 0));
    }),
  );
  return { data: [Array.from(times, (t) => t ?? null), ...out], bands: cols.slice(1).map((_, i) => ({ series: [i + 2, i + 1] as [number, number] })) };
}

/** Every line from its own start: its first value that is not 0 counts as 100, so lines of different units compare by form. */
export function toIndex(data: readonly ArrayLike<number | null | undefined>[]): (number | null)[][] {
  const [times = [], ...cols] = data;
  return [
    Array.from(times, (t) => t ?? null),
    ...cols.map((col) => {
      const ys = Array.from(col, (v) => v ?? null);
      const base = Math.abs(ys.find((v) => v) ?? 0);
      return ys.map((v) => (v == null || !base ? v : (v / base) * 100));
    }),
  ];
}

/** Adds the ends of a time span to aligned data, so graphs with different points draw the same stretch of time. */
export function withSpan<T extends (number | null)[][]>(data: T, [from, to]: [number, number]): (number | null)[][] {
  const [times = [], ...cols] = data;
  if (!times.length) return data;
  const pre = times[0]! > from;
  const post = times.at(-1)! < to;
  return [[...(pre ? [from] : []), ...times, ...(post ? [to] : [])], ...cols.map((c) => [...(pre ? [null] : []), ...c, ...(post ? [null] : [])])];
}

/** One series boiled down for a table or donut. */
export interface SeriesSummary {
  label: string;
  color: string;
  points: [number, number][];
  last: number | undefined;
  min: number | undefined;
  avg: number | undefined;
  max: number | undefined;
  sum: number;
}

export function summarize(series: { label: string; color: string; points: [number, number][] | null }[]): SeriesSummary[] {
  return series.map(({ label, color, points }) => {
    const pts = points ?? [];
    const ys = pts.map((p) => p[1]).filter(Number.isFinite);
    const sum = ys.reduce((a, b) => a + b, 0);
    return { label, color, points: pts, last: ys.at(-1), min: ys.length ? Math.min(...ys) : undefined, avg: ys.length ? sum / ys.length : undefined, max: ys.length ? Math.max(...ys) : undefined, sum };
  });
}

/** What a donut slice measures: counts add up over the range, anything else (bytes, cores, %) is read now. */
export const sliceValue = (s: SeriesSummary, unit: string | undefined) => (unit === "count" ? s.sum : (s.last ?? 0));

export interface Slice {
  label: string;
  color: string;
  value: number;
  share: number;
}

/**
 * Donut slices, largest first (read clockwise from 12 o'clock); past `max`
 * the smallest merge into one Other slice so no sliver is unreadable.
 */
export function donutSlices(items: { label: string; color: string; value: number }[], max: number, otherColor = "#8b8b90"): Slice[] {
  const pos = items.filter((x) => Number.isFinite(x.value) && x.value > 0).sort((a, b) => b.value - a.value);
  const total = pos.reduce((a, b) => a + b.value, 0);
  if (!total) return [];
  const keep = pos.length > max ? pos.slice(0, Math.max(1, max - 1)) : pos;
  const rest = pos.slice(keep.length).reduce((a, b) => a + b.value, 0);
  const out = keep.map((x) => ({ ...x, share: x.value / total }));
  if (rest > 0) out.push({ label: `Other (${pos.length - keep.length})`, color: otherColor, value: rest, share: rest / total });
  return out;
}
