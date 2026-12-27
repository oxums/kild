// Histogram results (buckets × time) shaped for the heatmap, the histogram
// view and the percentile lines drawn over them. Percentiles interpolate
// within a bucket on a log scale, as core/telemetry/ql does, so lines match
// the server's | p95.
import type { QueryResult } from "./api";

export interface Bucket {
  lo: number;
  hi: number;
}

export interface HeatGrid {
  times: number[];
  buckets: Bucket[];
  /** cells[time][bucket] */
  cells: number[][];
  max: number;
  total: number;
}

/** Merges every group of a histogram result into one grid, trimmed to the buckets that hold data. */
export function heatGrid(r: Pick<QueryResult, "buckets" | "heat">): HeatGrid {
  const nb = r.buckets.length;
  const byTime = new Map<number, number[]>();
  for (const h of r.heat) {
    h.times.forEach((t, i) => {
      let row = byTime.get(t);
      if (!row) byTime.set(t, (row = new Array<number>(nb).fill(0)));
      const c = h.counts[i] ?? [];
      for (let b = 0; b < nb; b++) row[b]! += c[b] ?? 0;
    });
  }
  const times = [...byTime.keys()].sort((a, b) => a - b);
  let first = nb;
  let last = -1;
  for (const row of byTime.values())
    row.forEach((x, b) => {
      if (x > 0) {
        first = Math.min(first, b);
        last = Math.max(last, b);
      }
    });
  if (last < 0) return { times, buckets: [], cells: times.map(() => []), max: 0, total: 0 };
  const buckets = r.buckets.slice(first, last + 1).map((b) => ({ lo: b.lo, hi: b.hi > 0 ? b.hi : Infinity }));
  let max = 0;
  let total = 0;
  const cells = times.map((t) => {
    const row = byTime.get(t)!.slice(first, last + 1);
    for (const x of row) {
      max = Math.max(max, x);
      total += x;
    }
    return row;
  });
  return { times, buckets, cells, max, total };
}

/** The grid over a whole stretch of time, with empty columns where it has none, so it lines up with the graphs above and under it. */
export function spanGrid(g: HeatGrid, [from, to]: [number, number], stepMs: number): HeatGrid {
  const n = Math.round((to - from) / stepMs);
  if (!g.times.length || n <= g.times.length || n > 5000) return g;
  const at = new Map(g.times.map((t, i) => [t, i]));
  const times = Array.from({ length: n }, (_, i) => from + i * stepMs);
  if (times.filter((t) => at.has(t)).length !== g.times.length) return g; // another phase: keep what there is
  return { ...g, times, cells: times.map((t) => g.cells[at.get(t) ?? -1] ?? new Array<number>(g.buckets.length).fill(0)) };
}

/** The q-quantile of bucket counts, or null with no data. */
export function quantile(counts: number[], buckets: Bucket[], q: number): number | null {
  const total = counts.reduce((a, b) => a + b, 0);
  if (total <= 0) return null;
  const rank = q * total;
  let seen = 0;
  for (let b = 0; b < counts.length; b++) {
    const x = counts[b]!;
    if (x <= 0) continue;
    if (seen + x >= rank) {
      const f = (rank - seen) / x;
      const { lo, hi } = buckets[b]!;
      if (!Number.isFinite(hi)) return lo;
      return lo > 0 ? lo * Math.pow(hi / lo, f) : lo + (hi - lo) * f;
    }
    seen += x;
  }
  return buckets.at(-1)?.lo ?? null;
}

/** The mean, from bucket midpoints (geometric for log buckets). */
export function mean(counts: number[], buckets: Bucket[]): number | null {
  let n = 0;
  let sum = 0;
  counts.forEach((x, b) => {
    const { lo, hi } = buckets[b]!;
    const mid = !Number.isFinite(hi) ? lo : lo > 0 ? Math.sqrt(lo * hi) : (lo + hi) / 2;
    n += x;
    sum += x * mid;
  });
  return n > 0 ? sum / n : null;
}

export type LineKey = "p50" | "p90" | "p95" | "p99" | "avg";
export const LINE_KEYS: LineKey[] = ["p50", "p90", "p95", "p99", "avg"];
const Q: Record<Exclude<LineKey, "avg">, number> = { p50: 0.5, p90: 0.9, p95: 0.95, p99: 0.99 };

/** One value per time of the grid for a percentile or the average. */
export function line(g: HeatGrid, key: LineKey): (number | null)[] {
  return g.cells.map((row) => (key === "avg" ? mean(row, g.buckets) : quantile(row, g.buckets, Q[key])));
}

/** Reads ui.query.percentile_lines ("p50, p99") into known keys. */
export function parseLines(spec: string): LineKey[] {
  return spec
    .split(",")
    .map((s) => s.trim().toLowerCase())
    .filter((s): s is LineKey => (LINE_KEYS as string[]).includes(s));
}

/** Every time merged: the histogram view's bars. */
export function bars(g: HeatGrid): (Bucket & { count: number })[] {
  return g.buckets.map((b, i) => ({ ...b, count: g.cells.reduce((a, row) => a + (row[i] ?? 0), 0) }));
}

/** Cell opacity: log scale so a few slow requests still show next to thousands of fast ones. */
export function intensity(count: number, max: number): number {
  if (count <= 0 || max <= 0) return 0;
  return 0.12 + 0.88 * (Math.log1p(count) / Math.log1p(max));
}

/** A duration in ms, short: 0.4ms, 12ms, 1.2s, 3.5min. */
export function fmtMs(v: number): string {
  if (!Number.isFinite(v)) return "∞";
  if (v < 1) return `${+v.toPrecision(2)}ms`;
  if (v < 1000) return `${+v.toPrecision(3)}ms`;
  if (v < 60_000) return `${+(v / 1000).toPrecision(3)}s`;
  if (v < 3_600_000) return `${+(v / 60_000).toPrecision(3)}min`;
  return `${+(v / 3_600_000).toPrecision(3)}h`;
}

function scaled(v: number, base: number, units: string[]): string {
  let i = 0;
  while (Math.abs(v) >= base && i < units.length - 1) {
    v /= base;
    i++;
  }
  return `${+v.toPrecision(3)} ${units[i]}`;
}

/** A value in the result's unit. */
export function fmtUnit(v: number | null | undefined, unit?: string): string {
  if (v == null || !Number.isFinite(v)) return "–";
  switch (unit) {
    case "ms":
      return fmtMs(v);
    case "s":
      return fmtMs(v * 1000);
    case "%":
      return `${+v.toPrecision(3)}%`;
    case "B":
    case "bytes":
      return scaled(v, 1024, ["B", "KiB", "MiB", "GiB", "TiB"]);
    case "B/s": // traffic counts in thousands, as in the network charts
      return scaled(v, 1000, ["B/s", "kB/s", "MB/s", "GB/s", "TB/s"]);
  }
  const n = Math.abs(v) >= 1000 ? Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 }).format(v) : `${+v.toPrecision(3)}`;
  return unit && unit !== "1" ? `${n} ${unit}` : n;
}
