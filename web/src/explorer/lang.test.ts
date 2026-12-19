import { describe, expect, it } from "vitest";
import type { QlSchema } from "./api";
import { applyCompletion, complete, contextAt, fmtStep, guessViz, parseChips, tokenize } from "./lang";

const kinds = (q: string) => tokenize(q).filter((t) => t.kind !== "space").map((t) => [t.kind, t.text]);

describe("tokenize", () => {
  it("covers every character exactly once", () => {
    for (const q of ["http{status>=500} rollup count by service | rate", 'logs{"timed out" OR level>=error} -- note', "(http / http{x=1}) * 100", "http{", 'logs{msg="unterminated']) {
      const ts = tokenize(q);
      expect(ts.map((t) => t.text).join("")).toBe(q);
      ts.forEach((t, i) => expect(t.start).toBe(i ? ts[i - 1]!.end : 0));
    }
  });

  it("classifies a RailQL query", () => {
    expect(kinds("http{status>=500} rollup count by service | rate")).toEqual([
      ["source", "http"],
      ["punct", "{"],
      ["field", "status"],
      ["op", ">="],
      ["number", "500"],
      ["punct", "}"],
      ["keyword", "rollup"],
      ["fn", "count"],
      ["keyword", "by"],
      ["field", "service"],
      ["punct", "|"],
      ["stage", "rate"],
    ]);
  });

  it("classifies Kild extras: custom fields, wildcards, OR, strings and comments", () => {
    expect(kinds("http{@user=42 OR service=api-*}")).toEqual([
      ["source", "http"],
      ["punct", "{"],
      ["custom", "@user"],
      ["op", "="],
      ["number", "42"],
      ["keyword", "OR"],
      ["field", "service"],
      ["op", "="],
      ["value", "api-*"],
      ["punct", "}"],
    ]);
    expect(kinds('-- why\nlogs{"timed out"}')).toEqual([
      ["comment", "-- why"],
      ["source", "logs"],
      ["punct", "{"],
      ["string", '"timed out"'],
      ["punct", "}"],
    ]);
  });
});

describe("contextAt", () => {
  const at = (q: string) => contextAt(q, q.length);
  it("knows what may come next", () => {
    expect(at("").kind).toBe("source");
    expect(at("http | ").kind).toBe("stage");
    expect(at("http rollup ").kind).toBe("fn");
    expect(at("http rollup count by ").kind).toBe("label");
    expect(at("http over ").kind).toBe("duration");
    expect(at("metric ").kind).toBe("metric");
    expect(at("http ").kind).toBe("keyword");
    expect(at("(http / ").kind).toBe("source");
  });

  it("knows the filter's source and field", () => {
    expect(at("http{")).toMatchObject({ kind: "field", source: "http" });
    expect(at("http{status=")).toMatchObject({ kind: "value", field: "status", source: "http" });
  });

  it("replaces the word being typed", () => {
    expect(at("http | ra")).toMatchObject({ kind: "stage", from: 7, to: 9, prefix: "ra" });
  });
});

describe("complete", () => {
  const schema = {
    sources: [{ name: "http", doc: "Requests", custom: true, fields: [{ name: "method", label: true, values: ["GET", "POST"] }, { name: "status", unit: "", doc: "HTTP status" }, { name: "service", label: true }] }],
    stages: [{ name: "rate", doc: "per second" }, { name: "p95", doc: "95th percentile" }],
    rollups: ["count", "histogram"],
    metrics: [],
    units: ["ms"],
  } as unknown as QlSchema;

  it("falls back to the built-in sources without a schema", () => {
    expect(complete(contextAt("ht", 2), undefined).map((c) => c.label)).toEqual(["http"]);
  });

  it("offers fields, @ and OR in a filter", () => {
    expect(complete(contextAt("http{", 5), schema).map((c) => c.label)).toEqual(["method", "status", "service", "@", "OR"]);
  });

  it("offers values, quoting ones that need it", () => {
    expect(complete(contextAt("http{method=", 12), schema).map((c) => c.insert)).toEqual(["GET", "POST"]);
    expect(complete(contextAt("http{service=", 13), schema, { services: ["api", "my api"] }).map((c) => c.insert)).toEqual(["api", '"my api"']);
  });

  it("puts prefix matches first and drops the exact word", () => {
    expect(complete(contextAt("http rollup co", 14), schema).map((c) => c.insert)).toEqual(["count"]);
    expect(complete(contextAt("http rollup histogram", 21), schema)).toEqual([]);
  });

  it("applies a completion over the typed word", () => {
    const c = contextAt("http ro", 7);
    const [item] = complete(c, schema);
    expect(item!.label).toBe("rollup");
    expect(applyCompletion("http ro", c, item!)).toEqual({ query: "http rollup ", caret: 12 });
  });
});

describe("parseChips", () => {
  it("reads Title: query pairs and skips broken ones", () => {
    expect(parseChips("A: http | rate; bad;  B : logs{msg:~foo} ; : nothing")).toEqual([
      { title: "A", query: "http | rate" },
      { title: "B", query: "logs{msg:~foo}" },
    ]);
  });
});

describe("fmtStep", () => {
  it("uses the largest whole unit", () => {
    expect([30_000, 60_000, 300_000, 3_600_000, 86_400_000, 1500].map(fmtStep)).toEqual(["30s", "1min", "5min", "1h", "1d", "1500ms"]);
  });
});

describe("guessViz", () => {
  it("reads the view from the query", () => {
    expect(guessViz("logs{level>=error}")).toBe("rows");
    expect(guessViz("http rollup histogram(total_duration)")).toBe("heatmap");
    expect(guessViz("http rollup histogram(total_duration) | p95")).toBe("line");
    expect(guessViz("http rollup count | rate")).toBe("line");
  });
});
