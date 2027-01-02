// Series broken down by their labels instead of over time: a donut (each
// series' share of the whole) and a table (now, average, peak per series,
// with a sparkline). Shared by dashboard panels and the query explorer.
// Donut rules from Morningstar's and Semrush's chart guides: largest slice
// first clockwise from 12 o'clock, at most a handful of slices (the rest merge
// into Other), and every slice labelled with its value beside the ring.
import { ArrowDown, ArrowUp, createLucideIcon } from "lucide-react";
import { motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useThemedColor } from "@/theme/colors";
import { useObsSetting } from "@/traces/settings";
import { donutSlices, sliceValue, type SeriesSummary } from "./logic";

const Empty = () => <div className="grid h-full place-items-center text-2xs text-fg-subtle">No data in this range</div>;

/** A ring of each series' share; hover a slice or its row to read it in the middle. */
export function Donut({ rows, unit, fmt, className }: { rows: SeriesSummary[]; unit: string | undefined; fmt: (v: number) => string; className?: string }) {
  const max = useObsSetting("ui.dashboards.donut_slices");
  const thick = useObsSetting("ui.dashboards.donut_thickness");
  const spring = useSpring("bouncy");
  const themed = useThemedColor();
  const [hover, setHover] = useState<number | null>(null);
  const slices = donutSlices(
    rows.map((r) => ({ label: r.label, color: themed(r.color), value: sliceValue(r, unit) })),
    max,
  );
  if (!slices.length) return <Empty />;
  const total = slices.reduce((a, s) => a + s.value, 0);
  const R = 40;
  const w = (R * thick) / 100;
  const gap = slices.length > 1 ? 0.006 : 0;
  const starts = slices.map((_, i) => slices.slice(0, i).reduce((a, x) => a + x.share, 0));
  const shown = hover != null ? slices[hover] : undefined;
  return (
    <div className={cn("@container flex h-full min-h-0 items-center gap-4", className)} onPointerLeave={() => setHover(null)}>
      <div className="relative aspect-square h-full max-h-full shrink-0">
        <svg viewBox="0 0 100 100" className="size-full -rotate-90" role="img" aria-label={slices.map((s) => `${s.label} ${Math.round(s.share * 100)}%`).join(", ")}>
          <circle cx={50} cy={50} r={R} fill="none" stroke="var(--color-line)" strokeWidth={w} opacity={0.5} />
          {slices.map((s, i) => {
            const from = starts[i]!;
            return (
              <motion.circle
                key={s.label}
                cx={50}
                cy={50}
                r={R}
                fill="none"
                stroke={s.color}
                strokeLinecap="butt"
                initial={{ pathLength: 0, pathOffset: from }}
                animate={{ pathLength: Math.max(0.001, s.share - gap), pathOffset: from + gap / 2, strokeWidth: hover === i ? w + 5 : w, opacity: hover == null || hover === i ? 1 : 0.35 }}
                transition={spring}
                onPointerEnter={() => setHover(i)}
                className="cursor-default"
              />
            );
          })}
        </svg>
        <div className="pointer-events-none absolute inset-0 grid place-items-center text-center">
          <div className="flex max-w-[60%] flex-col items-center">
            <span className="w-full truncate text-2xs text-fg-subtle">{shown ? shown.label : "Total"}</span>
            <span className="font-display text-base leading-5 font-semibold text-fg tabular-nums">{fmt(shown ? shown.value : total)}</span>
          </div>
        </div>
      </div>
      <ul className="hidden min-w-0 flex-1 flex-col gap-0.5 overflow-y-auto text-2xs @[14rem]:flex">
        {slices.map((s, i) => (
          <li
            key={s.label}
            onPointerEnter={() => setHover(i)}
            className={cn("flex h-5 min-w-0 items-center gap-1.5 rounded-sm px-1 transition-opacity duration-[calc(160ms*var(--k-dur,1))]", hover != null && hover !== i && "opacity-40")}
          >
            <span className="size-1.5 shrink-0 rounded-full" style={{ background: s.color }} />
            <span className="min-w-0 flex-1 truncate text-fg-muted">{s.label}</span>
            <span className="font-mono text-fg tabular-nums">{fmt(s.value)}</span>
            <span className="w-[4.5ch] text-right font-mono text-fg-subtle tabular-nums">{Math.round(s.share * 100)}%</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

type Col = "label" | "last" | "avg" | "max";
const COLS: { id: Col; label: string }[] = [
  { id: "label", label: "Series" },
  { id: "last", label: "Now" },
  { id: "avg", label: "Avg" },
  { id: "max", label: "Max" },
];

/** One row per series: now, average and peak over the range, a sparkline, and a bar of "now" against the largest. Click a column to sort. */
export function SeriesTable({ rows, fmt, className }: { rows: SeriesSummary[]; fmt: (v: number) => string; className?: string }) {
  const spring = useSpring("snappy");
  const themed = useThemedColor();
  const [sort, setSort] = useState<{ col: Col; desc: boolean }>({ col: "last", desc: true });
  if (!rows.length) return <Empty />;
  const top = Math.max(0, ...rows.map((r) => r.last ?? 0));
  const sorted = [...rows].sort((a, b) => {
    const d = sort.col === "label" ? a.label.localeCompare(b.label) : (a[sort.col] ?? -Infinity) - (b[sort.col] ?? -Infinity);
    return sort.desc ? -d : d;
  });
  const cell = (v: number | undefined) => (v === undefined ? "–" : fmt(v));
  return (
    <div className={cn("h-full overflow-auto", className)}>
      <table className="w-full table-fixed border-collapse text-left text-xs">
        <thead className="sticky top-0 z-10 bg-surface text-2xs text-fg-subtle">
          <tr>
            {COLS.map((c) => (
              <th key={c.id} className={cn("py-1 font-medium", c.id === "label" ? "w-[38%] pr-2" : "px-1 text-right")} aria-sort={sort.col === c.id ? (sort.desc ? "descending" : "ascending") : undefined}>
                <button
                  type="button"
                  onClick={() => setSort((s) => ({ col: c.id, desc: s.col === c.id ? !s.desc : c.id !== "label" }))}
                  className={cn("inline-flex items-center gap-0.5 rounded-sm outline-none k-ring hover:text-fg", sort.col === c.id && "text-fg-muted")}
                >
                  {c.label}
                  <span className="inline-grid size-2.5 place-items-center">{sort.col === c.id && (sort.desc ? <ArrowDown size={10} /> : <ArrowUp size={10} />)}</span>
                </button>
              </th>
            ))}
            <th className="w-[22%] py-1 pl-2 font-medium">
              <span className="sr-only">Trend</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {sorted.map((r) => (
            <motion.tr key={r.label} layout="position" transition={spring} className="border-t border-line">
              <td className="relative py-1 pr-2">
                {/* now, against the largest "now": a toplist bar behind the name */}
                <motion.span
                  aria-hidden
                  className="absolute inset-y-0.5 left-0 w-full origin-left rounded-sm"
                  style={{ background: themed(r.color), opacity: 0.14 }}
                  initial={false}
                  animate={{ scaleX: top > 0 ? Math.max(0, (r.last ?? 0) / top) : 0 }}
                  transition={spring}
                />
                <span className="relative flex min-w-0 items-center gap-1.5">
                  <span className="size-1.5 shrink-0 rounded-full" style={{ background: themed(r.color) }} />
                  <span className="truncate" title={r.label}>
                    {r.label}
                  </span>
                </span>
              </td>
              <td className="px-1 py-1 text-right font-mono text-fg tabular-nums">{cell(r.last)}</td>
              <td className="px-1 py-1 text-right font-mono text-fg-muted tabular-nums">{cell(r.avg)}</td>
              <td className="px-1 py-1 text-right font-mono text-fg-muted tabular-nums">{cell(r.max)}</td>
              <td className="py-1 pl-2">
                <Spark points={r.points} color={themed(r.color)} className="mt-0 h-4" />
              </td>
            </motion.tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

/** A tiny sparkline (SVG, no axes). max: what its top stands for; without it the highest point. */
export function Spark({ points, color, max, className }: { points: [number, number][]; color: string; max?: number; className?: string }) {
  if (points.length < 2) return <div className={cn("mt-1 h-6", className)} />;
  const xs = points.map((p) => p[0]);
  const ys = points.map((p) => p[1]);
  const [x0, x1] = [Math.min(...xs), Math.max(...xs)];
  const [y0, y1] = [Math.min(0, ...ys), max ?? Math.max(...ys)];
  const path = points.map(([x, y], i) => `${i ? "L" : "M"}${((x - x0) / (x1 - x0 || 1)) * 100},${24 - ((y - y0) / (y1 - y0 || 1)) * 22}`).join(" ");
  return (
    <svg viewBox="0 0 100 24" preserveAspectRatio="none" className={cn("mt-1 h-6 w-full", className)} aria-hidden>
      <path d={path} fill="none" stroke={color} strokeWidth={1.5} vectorEffect="non-scaling-stroke" />
    </svg>
  );
}

/** Lucide has no step-chart glyph: axes as in ChartLine, a staircase for the line. */
export const ChartStep = createLucideIcon("chart-step", [
  ["path", { d: "M3 3v16a2 2 0 0 0 2 2h16", key: "axes" }],
  ["path", { d: "M7 16v-4h4V9h4V6h4", key: "steps" }],
]);
