import { describe, expect, it } from "vitest";
import { buildWaterfall, filterValue, fmtUs, parentIndex, selfTimeUs, ticks, traceQuerySuggestions, visibleRows } from "./logic";
import { matches, tokens } from "./mock";
import type { Span } from "./types";

const sp = (spanId: string, parentSpanId: string | undefined, startUs: number, durationUs: number, o: Partial<Span> = {}): Span => ({
  traceId: "t",
  spanId,
  parentSpanId,
  name: spanId,
  service: "web",
  startUs,
  durationUs,
  error: false,
  attributes: {},
  resource: {},
  events: [],
  ...o,
});

describe("buildWaterfall", () => {
  const spans = [
    sp("c2", "b", 1_500, 200, { service: "db" }),
    sp("a", undefined, 1_000, 1_000),
    sp("b", "a", 1_100, 800, { service: "api" }),
    sp("c1", "b", 1_200, 100, { service: "db", error: true }),
    sp("d", "a", 1_950, 50),
  ];

  it("orders rows depth-first with children by start, and computes depth", () => {
    const w = buildWaterfall(spans);
    expect(w.rows.map((r) => [r.span.spanId, r.depth])).toEqual([
      ["a", 0],
      ["b", 1],
      ["c1", 2],
      ["c2", 2],
      ["d", 1],
    ]);
    expect(w.rows[0]!.descendants).toBe(4);
    expect(w.rows[1]!.children).toBe(2);
    expect(w.errors).toBe(1);
    expect(w.services).toEqual(["web", "api", "db"]);
  });

  it("places bars as fractions of the trace", () => {
    const w = buildWaterfall(spans);
    expect(w.startUs).toBe(1_000);
    expect(w.durationUs).toBe(1_000);
    const b = w.rows.find((r) => r.span.spanId === "b")!;
    expect(b.left).toBeCloseTo(0.1);
    expect(b.width).toBeCloseTo(0.8);
    const root = w.rows[0]!;
    expect(root.left).toBe(0);
    expect(root.width).toBe(1);
  });

  it("keeps spans whose parent is missing as flagged roots", () => {
    const w = buildWaterfall([sp("a", undefined, 0, 100), sp("x", "gone", 50, 10), sp("y", "x", 55, 2)]);
    const x = w.rows.find((r) => r.span.spanId === "x")!;
    expect(x.depth).toBe(0);
    expect(x.orphan).toBe(true);
    expect(w.rows.find((r) => r.span.spanId === "y")!.depth).toBe(1);
    expect(w.rows.find((r) => r.span.spanId === "a")!.orphan).toBe(false);
  });

  it("survives cycles and self-parents without losing spans", () => {
    const w = buildWaterfall([sp("p", "q", 0, 10), sp("q", "p", 1, 5), sp("s", "s", 2, 1)]);
    expect(w.rows.map((r) => r.span.spanId).sort()).toEqual(["p", "q", "s"]);
  });

  it("handles an empty trace", () => {
    expect(buildWaterfall([]).rows).toEqual([]);
  });
});

describe("visibleRows and parentIndex", () => {
  const w = buildWaterfall([sp("a", undefined, 0, 100), sp("b", "a", 10, 50), sp("c", "b", 20, 10), sp("d", "a", 70, 10)]);
  it("hides collapsed subtrees", () => {
    expect(visibleRows(w.rows, new Set(["b"])).map((r) => r.span.spanId)).toEqual(["a", "b", "d"]);
    expect(visibleRows(w.rows, new Set(["a"])).map((r) => r.span.spanId)).toEqual(["a"]);
    expect(visibleRows(w.rows, new Set(["c"])).length).toBe(4); // a leaf has nothing to hide
  });
  it("finds the parent row", () => {
    const v = visibleRows(w.rows, new Set());
    expect(parentIndex(v, 2)).toBe(1);
    expect(parentIndex(v, 3)).toBe(0);
    expect(parentIndex(v, 0)).toBe(-1);
  });
});

describe("time helpers", () => {
  it("formats microseconds", () => {
    expect(fmtUs(850)).toBe("850µs");
    expect(fmtUs(1_234)).toBe("1.23ms");
    expect(fmtUs(12_340)).toBe("12.3ms");
    expect(fmtUs(1_240_000)).toBe("1.24s");
    expect(fmtUs(125_000_000)).toBe("2m 5s");
  });
  it("makes nice ticks", () => {
    expect(ticks(1_000, 5)).toEqual([0, 200, 400, 600, 800, 1000]);
    expect(ticks(0)).toEqual([0]);
  });
  it("computes self time from overlapping children", () => {
    const parent = sp("p", undefined, 0, 100);
    expect(selfTimeUs(parent, [sp("a", "p", 10, 30), sp("b", "p", 20, 30), sp("c", "p", 90, 50)])).toBe(100 - 40 - 10);
  });
});

describe("mock filter syntax", () => {
  it("tokenizes quotes", () => {
    expect(tokens('name="GET /a" status=error words')).toEqual(["name=GET /a", "status=error", "words"]);
  });
  it("matches fields, levels and words", () => {
    const get = (k: string) => ({ name: "GET /orders", status: "error", level: "warn", "@http.route": "/orders" })[k];
    expect(matches("status=error @http.route=/orders", get, "GET /orders")).toBe(true);
    expect(matches("status!=error", get, "")).toBe(false);
    expect(matches("level>=warn", get, "")).toBe(true);
    expect(matches("level>=error", get, "")).toBe(false);
    expect(matches("orders", get, "GET /orders")).toBe(true);
    expect(matches("name=GET*", get, "")).toBe(true);
  });
});

describe("traceQuerySuggestions", () => {
  const seen = { names: ["GET /orders", "db.query"], services: ["api"] };
  it("completes a key, then its values, in the last term only", () => {
    expect(traceQuerySuggestions("kind=server st", seen)).toEqual(["kind=server status="]);
    expect(traceQuerySuggestions("status=", seen)).toEqual(["status=error", "status=ok"]);
    expect(traceQuerySuggestions("-kind=c", seen)).toEqual(["-kind=client", "-kind=consumer"]);
  });
  it("quotes names with spaces and offers seen services", () => {
    expect(traceQuerySuggestions("name=", seen)).toEqual(['name="GET /orders"', "name=db.query"]);
    expect(traceQuerySuggestions("service=a", seen)).toEqual(["service=api"]);
  });
  it("writes values as the server's filter reads them back", () => {
    // core/telemetry/query, quoted: \" is a quote, backslashes elsewhere are themselves
    expect(["GET", "C:\\new dir", 'say "hi"', "C:\\a b\\", "f(x)", 'x\\"', "~x", ""].map(filterValue)).toEqual(["GET", '"C:\\new dir"', '"say \\"hi\\""', '"C:\\a b\\\\"', '"f(x)"', '"x\\\\\\""', '"~x"', '""']);
    expect(traceQuerySuggestions("name=", { names: ['say "hi"'], services: [] })).toEqual(['name="say \\"hi\\""']);
  });
  it("offers nothing once a term is complete", () => {
    expect(traceQuerySuggestions("status=error", seen)).toEqual([]);
  });
});
