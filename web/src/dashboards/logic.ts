// Dashboard helpers: ranges, value formatting per unit, panel colours, and
// series → uPlot's aligned columns.
import { bytes, cores, rate } from "@/lib/format";
import { fmtUs } from "@/traces/logic";
import { parsePalette } from "@/traces/settings";
import type { Series } from "@/traces/types";
import type { DashRange, Panel, PanelKind, Signal, Unit } from "./types";

export const RANGES: DashRange[] = ["5m", "15m", "1h", "6h", "24h", "7d", "30d"];
export const RANGE_MS: Record<DashRange, number> = { "5m": 3e5, "15m": 9e5, "1h": 36e5, "6h": 216e5, "24h": 864e5, "7d": 6048e5, "30d": 2592e6 };
export const isRange = (v: unknown): v is DashRange => typeof v === "string" && (RANGES as string[]).includes(v);

export const UNITS: Unit[] = ["none", "count", "percent", "bytes", "bps", "ms", "s", "cores"];
export const KINDS: PanelKind[] = ["line", "area", "bar", "stat", "logs", "traces", "heatmap", "histogram"];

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

/** Which signals a panel kind may use (the server's NormalizeDashboard rules). */
export function signalsFor(kind: PanelKind): Signal[] {
  if (kind === "traces") return ["traces"];
  if (kind === "logs") return ["logs", "query"];
  if (kind === "heatmap" || kind === "histogram") return ["query"];
  return ["metrics", "logs", "traces", "query"];
}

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

/** A result's time range and step: align() fills it, with 0 where a series has no point. */
export interface Grid {
  startMs: number;
  endMs: number;
  stepMs: number;
}
// Most points a filled grid adds per series; past it the chart keeps the points it has.
const GRID_MAX = 5000;
const DURATION_UNITS = new Set(["ms", "s", "us", "µs", "ns"]);

/**
 * The grid to fill a result with, or null: counts, rates and shares are 0
 * where nothing happened; durations (p95 of nothing) keep their gap.
 */
export const zeroGrid = (r: Grid & { unit?: string }, on: boolean): Grid | null => (on && !DURATION_UNITS.has(r.unit ?? "") ? r : null);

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
  const empty = grid ? 0 : null;
  const cols = series.map((s) => {
    const col: (number | null)[] = Array.from({ length: times.length }, () => empty);
    for (const [t, v] of s.points ?? []) col[ix.get(t)!] = v;
    return col;
  });
  return [times, ...cols];
}

/** A series' legend name: the group label value (service ids become names), else the metric name. */
export function seriesName(s: Series, groupBy: string | undefined, names: Record<string, string>): string {
  const v = groupBy ? s.labels?.[groupBy] : undefined;
  if (v) return names[v] ?? (groupBy === "replica" ? `replica ${v}` : v);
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
