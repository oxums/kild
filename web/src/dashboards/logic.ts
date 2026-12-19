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

/** Series of different timestamps → [times, ...one column per series] with nulls for gaps. */
export function align(series: { points: [number, number][] | null }[]): [number[], ...(number | null)[][]] {
  const times = [...new Set(series.flatMap((s) => (s.points ?? []).map((p) => p[0])))].sort((a, b) => a - b);
  const ix = new Map(times.map((t, i) => [t, i]));
  const cols = series.map((s) => {
    const col: (number | null)[] = Array.from({ length: times.length }, () => null);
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
