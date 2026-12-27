import { describe, expect, it } from "vitest";
import { AxisGroup } from "@/dashboards/axisGroup";
import { showAs, toIndex, withSpan } from "@/dashboards/logic";
import { panelViz } from "@/dashboards/Panel";
import { normalize, placeDiagnostics, QueryError, type QueryResult, type ResultGraph } from "./api";
import { canJoin, follow, graphsIn, graphsOf, isJoined, joined, keepViews, timeSpan, titleOf, vizList, vizParam } from "./graphs";
import { heatGrid, spanGrid } from "./heat";
import { mockQuery } from "./mock";
import { changeSince, colorOrder, seriesId, seriesLabel } from "./ResultView";

const base = { startMs: 0, endMs: 100, stepMs: 10, warnings: [], labels: [], series: [], plan: { source: "metrics" as const, steps: [], tookMs: 1 } };
const result = (o: Partial<Parameters<typeof normalize>[0]>): QueryResult => normalize({ ...base, kind: "gauge", ...o } as Parameters<typeof normalize>[0]);
const graph = (o: Partial<ResultGraph>): ResultGraph => ({ query: "metric cpu", parts: [0], errors: [], result: result({}), ...o });
const line = graph({});
const heat = graph({ query: "http rollup histogram(total_duration)", result: result({ kind: "histogram" }) });
const dead = graph({ result: undefined });

describe("views of several graphs", () => {
  it("reads one per graph, and lets an unfit or missing one take what fits", () => {
    expect(vizList([line, heat, line], "bar,line,heatmap")).toEqual(["bar", "line", "line"]);
    expect(vizList([line, heat], "bar,")).toEqual(["bar", "heatmap"]);
    expect(vizList([line, heat], undefined)).toEqual(["line", "heatmap"]);
    expect(vizList([line, line], "table")).toEqual(["table", "table"]);
  });
  it("keeps only the views that were chosen", () => {
    expect(vizParam([line, heat], ["line", "heatmap"])).toBeUndefined();
    expect(vizParam([line, heat], ["bar", "heatmap"])).toBe("bar,");
    expect(vizList([line, heat], vizParam([line, heat], ["line", "number"]))).toEqual(["line", "number"]);
  });
  it("joins lines of different units only for a lone indexed", () => {
    expect(isJoined([line, line], "indexed")).toBe(true);
    expect(isJoined([line, line], "indexed,")).toBe(false);
    expect(isJoined([line, heat], "indexed")).toBe(false);
    expect(canJoin([line, dead])).toBe(false);
    const cpu = graph({ result: result({ unit: "cores", series: [{ labels: {}, points: [[0, 1]] }] }) });
    const mem = graph({ query: "metric memory | sum", parts: [1], result: result({ unit: "B", series: [{ labels: {}, points: [[0, 5]], part: 1 }] }) });
    const j = joined([cpu, mem]);
    expect(j.unit).toBeUndefined();
    expect(j.series.map((s) => seriesLabel(s, j.series, {}))).toEqual(["cpu", "memory"]);
  });
  it("counts the graphs of a text before it is answered", () => {
    expect(graphsIn("a ; b & c ;")).toBe(2);
    expect(graphsIn("")).toBe(1);
  });
  it("calls a graph by its name or its query", () => {
    expect(titleOf(graph({ query: "metric cpu |\n sum | compare 1d" }))).toBe("metric cpu | sum");
    expect(titleOf(graph({ name: "CPU" }))).toBe("CPU");
  });
});

describe("an edited query", () => {
  it("goes on from the graphs it had", () => {
    expect(follow(["a", "b"], ["b", "a"])).toEqual([1, 0]);
    expect(follow(["a", "b"], ["a", "c"])).toEqual([0, 1]);
    expect(follow(["a"], ["a", "b"])).toEqual([0, -1]);
    expect(follow(["a", "a"], ["a", "a", "a"])).toEqual([0, 1, -1]);
    expect(follow(["a", "b"], ["c"])).toEqual([-1]);
  });
  it("keeps the view of each graph", () => {
    expect(keepViews("bar,heatmap", "a ; b", "b ; a")).toBe("heatmap,bar");
    expect(keepViews("bar,heatmap", "a ; b", "a ; c")).toBe("bar,heatmap");
    expect(keepViews("bar", "a", "a ; b")).toBe("bar,");
    expect(keepViews("bar,heatmap", "a ; b", "b")).toBe("heatmap");
    expect(keepViews("indexed", "a ; b", "a ; b ; c")).toBe("indexed");
    expect(keepViews("indexed", "a", "a ; b")).toBe("indexed,");
    expect(keepViews("bar", "a", "b")).toBeUndefined();
    expect(keepViews("bar,heatmap", "a ; b", "c ; d")).toBeUndefined();
    expect(keepViews(undefined, "a ; b", "b ; a")).toBeUndefined();
  });
  it("counts the graphs an & of different units made", () => {
    const gs = [graph({}), graph({ parts: [1] }), graph({ parts: [2] })];
    expect(keepViews("bar,,table", "a & b ; c", "c ; a & b", gs)).toBe("table,bar,");
  });
});

describe("one time axis", () => {
  it("covers every step of the range for all graphs", () => {
    const late = result({ startMs: 5, series: [{ labels: {}, points: [[40, 1]] }] });
    const early = result({ startMs: 5, series: [{ labels: {}, points: [[0, 1], [10, 2]] }] });
    expect(timeSpan([late], false)).toEqual([10, 90]);
    expect(timeSpan([late, early], false)).toEqual([0, 90]);
    expect(timeSpan([late, early], true)).toEqual([0, 100]);
    expect(timeSpan([result({})], false)).toBeUndefined();
  });
  it("adds the ends without making up values", () => {
    expect(withSpan([[10, 20], [1, 2]], [0, 30])).toEqual([[0, 10, 20, 30], [null, 1, 2, null]]);
    expect(withSpan([[0, 30], [1, 2]], [0, 30])).toEqual([[0, 30], [1, 2]]);
    expect(withSpan([[], []], [0, 30])).toEqual([[], []]);
  });
  it("gives a heatmap a column for every step", () => {
    const g = heatGrid({ buckets: [{ lo: 1, hi: 2 }], heat: [{ labels: {}, times: [20], counts: [[3]] }] });
    expect(spanGrid(g, [0, 40], 10)).toMatchObject({ times: [0, 10, 20, 30], cells: [[0], [0], [3], [0]] });
    expect(spanGrid(g, [5, 45], 10)).toBe(g);
  });
  it("gives every graph the widest labels, and redraws the others when that changes", async () => {
    const a = {};
    const b = {};
    const drawn: string[] = [];
    const axes = new AxisGroup();
    axes.join(a, () => drawn.push("a"));
    const leave = axes.join(b, () => drawn.push("b"));
    expect(axes.fit(a, 30)).toBe(30);
    expect(axes.fit(b, 50)).toBe(50);
    await Promise.resolve();
    expect(drawn).toEqual(["a", "b"]);
    expect(axes.fit(a, 30)).toBe(50);
    await Promise.resolve();
    expect(drawn).toHaveLength(2);
    leave();
    expect(axes.width).toBe(30);
  });
});

describe("lines", () => {
  it("starts every line at 100, from its first value that is not 0", () => {
    expect(toIndex([[1, 2, 3], [50, 100, 25], [0, 4, null], [0, 0, 0]])).toEqual([[1, 2, 3], [100, 200, 50], [0, 100, null], [0, 0, 0]]);
  });
  it("tells now from earlier in the legend", () => {
    const now = { labels: {}, points: [] };
    const past = { labels: {}, points: [], compareMs: 86_400_000 };
    const all = [now, past];
    expect(all.map((s) => seriesLabel(s, all, {}))).toEqual(["now", "a day earlier"]);
    const named = [{ ...now, name: "CPU", labels: { service: "s1" } }, { ...past, name: "CPU", labels: { service: "s1" } }];
    expect(named.map((s) => seriesLabel(s, named, { s1: "api" }))).toEqual(["api", "api, a day earlier"]);
  });
  it("keeps a service's colour in every graph, and tells the queries of one graph apart", () => {
    const s = (service: string, part: number) => ({ labels: { service }, points: [], part });
    const order = colorOrder([[s("api", 0), s("web", 0)], [s("web", 1), s("db", 1)]]);
    expect(order.get(seriesId(s("web", 1), false))).toBe(1);
    expect(order.size).toBe(3);
    expect(colorOrder([[s("api", 0), s("api", 1)]]).size).toBe(2);
    expect(colorOrder([[{ labels: {}, points: [], part: 0 }], [{ labels: {}, points: [], part: 1 }]]).size).toBe(2);
  });
  it("measures a change at the newest complete time", () => {
    const now = { labels: {}, points: [[0, 10], [10, 20], [20, 1]] as [number, number][] };
    const past = { labels: {}, points: [[0, 10], [10, 16], [20, 16]] as [number, number][] };
    expect(changeSince(now, past, 20)).toBe(0.25);
    expect(changeSince(now, { ...past, points: [] })).toBeUndefined();
    expect(changeSince(now, { ...past, points: [[10, 0]] }, 20)).toBeUndefined();
  });
});

describe("panels", () => {
  const p = { kind: "line" as const, signal: "query" as const, query: "metric cpu ; metric memory" };
  it("says a number for each when a query has several", () => {
    expect(showAs(p, "stat").views).toEqual(["stat", "stat"]);
    expect(showAs({ ...p, views: ["bar"] }, "table")).toMatchObject({ kind: "table", views: undefined });
    expect(showAs({ ...p, query: "metric cpu" }, "stat").views).toBeUndefined();
  });
  it("gives a graph without a view the panel's kind", () => {
    expect(vizList([line, line], panelViz({ ...p, kind: "bar", views: ["", "table"] }))).toEqual(["bar", "table"]);
    expect(vizList([line, line], panelViz({ ...p, kind: "bar", views: ["table"] }))).toEqual(["table", "bar"]);
    expect(panelViz({ ...p, kind: "indexed" })).toBe("indexed");
  });
  it("draws a histogram in a line panel as a heatmap, unless it is the only graph", () => {
    expect(vizList([line, heat], panelViz(p))).toEqual(["line", "heatmap"]);
    expect(vizList([line, heat], panelViz({ ...p, views: ["bar"] }))).toEqual(["bar", "heatmap"]);
    expect(vizList([heat], panelViz({ ...p, query: "http rollup histogram(total_duration)" }))).toEqual(["line"]);
  });
});

describe("diagnostics", () => {
  it("moves byte offsets onto the text", () => {
    const d = (start: number, end: number) => ({ code: "E", severity: "error" as const, message: "", fix: "", start, end });
    const q = 'metric cpu as "Zürich 🚀" ; nope';
    const at = new TextEncoder().encode(q.slice(0, q.indexOf("nope"))).length;
    const [x] = placeDiagnostics(q, [d(at, at + 4)]);
    expect(q.slice(x!.start, x!.end)).toBe("nope");
  });
});

describe("the mock", () => {
  const { run } = mockQuery();
  it("answers CPU and memory in one query", async () => {
    const r = await run("p", { query: "metric cpu | sum ; metric memory | sum" });
    expect(graphsOf(r).map((g) => g.result?.unit)).toEqual(["cores", "B"]);
  });
  it("splits different units, keeps one unit together, and leaves plain queries alone", async () => {
    const a = await run("p", { query: "metric cpu & metric memory" });
    expect(a.graphs).toHaveLength(2);
    expect(a.warnings[0]?.code).toBe("W_DIFFERENT_UNITS");
    expect((await run("p", { query: "metric memory & metric memory_limit" })).graphs).toHaveLength(1);
    expect((await run("p", { query: "metric cpu" })).graphs).toBeUndefined();
  });
  it("shows an error in the place of one graph, and throws when there is nothing else", async () => {
    const r = await run("p", { query: "metric cpu ; http rollup nope" });
    expect(r.graphs?.map((g) => [!!g.result, g.errors.length])).toEqual([[true, 0], [false, 1]]);
    await expect(run("p", { query: "http rollup nope ; http | nope" })).rejects.toBeInstanceOf(QueryError);
  });
  it("adds earlier lines", async () => {
    const r = await run("p", { query: "metric cpu | compare 1d, 7d" });
    expect(r.graphs?.[0]?.result?.series.map((s) => s.compareMs)).toEqual([undefined, 86_400_000, 604_800_000]);
  });
});
