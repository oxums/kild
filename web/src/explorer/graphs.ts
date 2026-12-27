// What the explorer and the panels need to draw a query with several graphs
// (D392): which view each takes, the time axis they share, and the one
// indexed chart that compares lines of different units.
import type { QueryResult, ResultGraph, ResultSeries } from "./api";
import { graphTexts, readCompare, splitParts } from "./lang";
import { vizFor, type Viz } from "./ResultView";

/** The graphs of an answer; a query with one is a list of one. */
export const graphsOf = (r: QueryResult): ResultGraph[] => (r.graphs?.length ? r.graphs : [{ query: r.asked ?? "", parts: [0], errors: [], result: r }]);

/** How many graphs a text asks for, before its answer says it (units may split an & further). */
export const graphsIn = (q: string) => Math.max(1, splitParts(q).filter((p) => p.sep !== "&").length);

const isLines = (g: ResultGraph) => !!g.result && vizFor(g.result.kind).includes("line") && g.result.kind !== "histogram";

/** Whether the graphs can be drawn as one, every line from 100: there are at least two with lines. */
export const canJoin = (gs: ResultGraph[]) => gs.filter(isLines).length > 1;

/**
 * A view per graph, from the address or a panel: names by place, separated by
 * commas ("line,heatmap"; an empty or unfit one takes what fits). One name
 * without a comma goes for every graph, and "indexed" then draws them together.
 */
export function vizList(gs: ResultGraph[], viz: string | undefined): Viz[] {
  const all = (viz ?? "").split(",");
  return gs.map((g, i) => {
    const fits = vizFor(g.result?.kind);
    const want = (all.length > 1 ? all[i] : all[0]) as Viz;
    return fits.includes(want) ? want : fits[0]!;
  });
}

/** Whether the lines of all graphs are drawn as one indexed chart. */
export const isJoined = (gs: ResultGraph[], viz: string | undefined) => viz === "indexed" && canJoin(gs);

/** The view list as it is kept: nothing when every graph takes what fits it. */
export function vizParam(gs: (ResultGraph | undefined)[], list: (Viz | undefined)[]): string | undefined {
  const own = list.map((v, i) => (v && v !== vizFor(gs[i]?.result?.kind)[0] ? v : ""));
  return own.some(Boolean) ? own.join(",") : undefined;
}

/** Which of the old texts each new one goes on from (-1: none): the same text, or the one in its place when that is gone and as many remain. */
export function follow(old: string[], next: string[]): number[] {
  const left = new Set(old.keys());
  const at = next.map((t) => {
    const k = [...left].find((i) => old[i] === t) ?? -1;
    left.delete(k);
    return k;
  });
  return at.map((k, i) => (k < 0 && old.length === next.length && left.has(i) ? i : k));
}

/** The views an edited query keeps, each graph its own; a query with no graph in common starts anew. `gs`: the graphs of `before`, once it is answered. */
export function keepViews(viz: string | undefined, before: string, after: string, gs?: ResultGraph[]): string | undefined {
  const groups = graphTexts(before);
  const old = groups.map((t) => t.join("\n&"));
  const next = graphTexts(after).map((t) => t.join("\n&"));
  if (!viz || (old.length === 1 && next.length === 1) || !next.some((t) => old.includes(t))) return undefined;
  if (viz === "indexed" && next.length > 1 && (gs?.length ?? old.length) > 1) return viz;
  const all = viz.split(",");
  let end = 0;
  const own = groups.map((t, k) => {
    const from = end;
    end += t.length;
    // an & between different units made more graphs than the text has
    const at = gs ? gs.flatMap((g, i) => ((g.parts[0] ?? 0) >= from && (g.parts[0] ?? 0) < end ? [i] : [])) : [k];
    return at.map((i) => (all.length > 1 ? (all[i] ?? "") : viz));
  });
  const list = follow(old, next).flatMap((k) => own[k] ?? [""]);
  if (list.length === 1) return list[0] || undefined;
  return list.some(Boolean) ? list.join(",") : undefined;
}

/** What a graph is called: its name, or its query. */
export const titleOf = (g: ResultGraph) => g.name ?? readCompare(g.query).bare.replace(/\s+/g, " ").trim();

const shortTitle = (g: ResultGraph) => g.name ?? /^metric\s+([\w.:]+)/.exec(g.query)?.[1] ?? titleOf(g);

/** The lines of all graphs as one answer without a unit, for the indexed view. */
export function joined(gs: ResultGraph[]): QueryResult {
  const lines = gs.filter(isLines);
  const series: ResultSeries[] = lines.flatMap((g) => g.result!.series.map((s) => ({ ...s, part: s.part ?? 0, name: s.name ?? shortTitle(g) })));
  return { ...lines[0]!.result!, kind: "gauge", unit: undefined, series };
}

/** The ends of the time axis all graphs share: every step of the range, whether a graph has data there or not. `cells`: a heatmap is among them, whose last column needs a step of its own. */
export function timeSpan(rs: QueryResult[], cells: boolean): [number, number] | undefined {
  let first = Infinity;
  let last = -Infinity;
  for (const r of rs) {
    for (const s of r.series) {
      first = Math.min(first, s.points[0]?.[0] ?? Infinity);
      last = Math.max(last, s.points.at(-1)?.[0] ?? -Infinity);
    }
    for (const h of r.heat) {
      first = Math.min(first, h.times[0] ?? Infinity);
      last = Math.max(last, h.times.at(-1) ?? -Infinity);
    }
  }
  const r = rs[0];
  if (!r || !Number.isFinite(first) || r.stepMs <= 0) return undefined;
  const from = first - Math.max(0, Math.floor((first - r.startMs) / r.stepMs)) * r.stepMs;
  const to = Math.max(last, from + Math.max(0, Math.floor((r.endMs - 1 - from) / r.stepMs)) * r.stepMs);
  return [from, cells ? to + r.stepMs : to];
}
