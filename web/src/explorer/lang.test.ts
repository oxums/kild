import { describe, expect, it } from "vitest";
import type { QlSchema } from "./api";
import { addedRanges, applyCompletion, complete, contextAt, fmtStep, fuzzy, ghostOf, guessViz, parseChips, tokenize } from "./lang";

const kinds = (q: string) => tokenize(q).filter((t) => t.kind !== "space").map((t) => [t.kind, t.text]);

describe("tokenize", () => {
  it("covers every character exactly once", () => {
    for (const q of ["http{status>=500} rollup count by service | rate", 'logs{"timed out" OR level>=error} -- note', "(http / http{x=1}) * 100", "http{", 'logs{msg="unterminated', "http{status>=500}\n  rollup count\n  | rate"]) {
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

  it("reads a query broken over lines like one on a single line", () => {
    expect(at("http{status>=500}\n  rollup count\n  | ").kind).toBe("stage");
    expect(at("http\n{").kind).toBe("field");
  });

  it("offers operators after a field, and values only after ones that take a value", () => {
    expect(at("http{status ")).toMatchObject({ kind: "op", field: "status" });
    expect(at("http{status")).toMatchObject({ kind: "field", prefix: "status" });
    expect(at("logs{@user.id=* ").kind).toBe("field");
  });

  it("knows a rollup's argument from a group and from a stage's", () => {
    expect(at("http rollup sum(")).toMatchObject({ kind: "arg", fn: "sum", source: "http" });
    expect(at("http rollup sum(to")).toMatchObject({ kind: "arg", prefix: "to" });
    expect(at("http rollup histogram(total_duration) | quantile(").kind).toBe("none");
    expect(at("(").kind).toBe("source");
    expect(at("http rollup sum ").kind).toBe("none");
  });

  it("knows where in the pipeline a keyword goes", () => {
    expect(at("http ")).toMatchObject({ kind: "keyword", after: "source" });
    expect(at("http{status=500} ")).toMatchObject({ after: "filter" });
    expect(at("http rollup count by service ")).toMatchObject({ after: "rollup", used: ["rollup", "by"] });
    expect(at("http rollup count | sum ")).toMatchObject({ after: "stage", stage: "sum", used: [] });
    expect(at("http rollup histogram(total_duration) ")).toMatchObject({ after: "rollup" });
    expect(at("(http rollup count) ")).toMatchObject({ after: "group" });
  });

  it("knows what flows into a pipe", () => {
    expect(at("http rollup histogram(total_duration) | ").input).toBe("histogram");
    expect(at("http rollup histogram(total_duration) | p95 | ").input).toBe("series");
    expect(at("http rollup count | ").input).toBe("counter");
    expect(at("http rollup count | rate | ").input).toBe("series");
  });

  it("marks an empty bar, where whole queries fit too", () => {
    expect(at("").whole).toBe(true);
    expect(at("p9").whole).toBe(true);
    expect(at("(ht").whole).toBe(false);
    expect(contextAt("ht | rate", 2).whole).toBe(false);
  });
});

describe("fuzzy", () => {
  it("matches letters in order and says which", () => {
    expect(fuzzy("http_status_class", "hsc")?.match).toEqual([0, 5, 12]);
    expect(fuzzy("total_duration", "dur")?.match).toEqual([6, 7, 8]);
    expect(fuzzy("count_distinct", "COUNT")?.match).toEqual([0, 1, 2, 3, 4]);
    expect(fuzzy("histogram", "co")).toBeNull();
    expect(fuzzy("upstream_req_duration", "xd")).toBeNull();
  });

  it("ranks a start over a word start over the middle over spread letters", () => {
    const score = (label: string, typed: string) => fuzzy(label, typed)!.score;
    expect(score("status", "sta")).toBeGreaterThan(score("http_status", "sta"));
    expect(score("http_status", "sta")).toBeGreaterThan(score("upstream_ms", "str"));
    expect(score("upstream_ms", "str")).toBeGreaterThan(score("http_status_class", "hsc"));
    expect(score("p95", "p9")).toBeGreaterThan(score("p95_long_name", "p9"));
  });

  it("needs the first letter at a word start when the letters are spread", () => {
    expect(fuzzy("total_duration", "oda")).toBeNull();
    expect(fuzzy("total_duration", "tdn")?.match).toEqual([0, 6, 13]);
  });
});

describe("complete", () => {
  const schema = {
    sources: [
      { name: "http", doc: "Requests", custom: true, rollups: true, fields: [{ name: "method", label: true, values: ["GET", "POST"] }, { name: "status", numeric: true, unit: "", doc: "HTTP status" }, { name: "service", label: true }, { name: "path", label: true, doc: "The path" }] },
      { name: "traces", doc: "Traces", rollups: false, fields: [{ name: "status", label: true, values: ["ok", "error"] }] },
    ],
    stages: [{ name: "avg", doc: "mean" }, { name: "rate", doc: "per second" }, { name: "p95", doc: "95th percentile" }, { name: "quantile", doc: "any percentile" }, { name: "sum", doc: "add series" }, { name: "to", doc: "convert" }],
    rollups: ["count", "sum", "histogram"],
    metrics: [],
    units: ["ms"],
    examples: [{ title: "p95 latency", query: "http rollup histogram(status) | p95" }],
  } as unknown as QlSchema;
  const labels = (q: string, opts = {}) => complete(contextAt(q, q.length), schema, opts).map((c) => c.label);

  it("falls back to the built-in sources without a schema", () => {
    expect(complete(contextAt("ht", 2), undefined).map((c) => c.label)).toEqual(["http"]);
  });

  it("offers fields, @ and OR in a filter", () => {
    expect(complete(contextAt("http{", 5), schema).map((c) => c.label)).toEqual(["method", "status", "service", "path", "@", "OR"]);
  });

  it("offers metric labels in a metric filter and after by", () => {
    expect(labels("metric cpu{")).toEqual(expect.arrayContaining(["service", "kind", "backend", "node"]));
    expect(labels("metric cpu{")).not.toContain("OR");
    expect(labels("metric cpu | sum by ")).toContain("project");
  });

  it("finds spread letters and marks them", () => {
    const [item] = complete(contextAt("http{svc", 8), schema);
    expect(item).toMatchObject({ label: "service", match: [0, 3, 5] });
  });

  it("offers the operators a field takes", () => {
    expect(labels("http{status ")).toEqual(["=", "!=", ">=", ">", "<=", "<", ":", ":~", "=~", "!~", "=*", "!=*"]);
    expect(labels("http{method ")).not.toContain(">=");
  });

  it("adds values seen in the data after the fixed ones, without repeats", () => {
    expect(labels("http{path=", { values: { path: ["/api", "/health"] } })).toEqual(["/api", "/health"]);
    expect(labels("http{method=", { values: { method: ["GET", "TRACE"] } })).toEqual(["GET", "POST", "TRACE"]);
    expect(labels("http{status=")).toEqual(["200", "400", "404", "500"]);
  });

  it("types a call with the caret between its parentheses, and keeps parentheses already there", () => {
    const c = contextAt("http rollup hi", 14);
    const [item] = complete(c, schema);
    expect(item).toMatchObject({ label: "histogram", insert: "histogram()", signature: "histogram(field)" });
    expect(applyCompletion("http rollup hi", c, item!)).toEqual({ query: "http rollup histogram()", caret: 22 });
    const edit = contextAt("http rollup su(status)", 14);
    expect(applyCompletion("http rollup su(status)", edit, complete(edit, schema)[0]!)).toEqual({ query: "http rollup sum(status)", caret: 15 });
  });

  it("offers number fields inside a rollup's parentheses", () => {
    expect(labels("http rollup sum(")).toEqual(["status", "@"]);
  });

  it("puts the stages that fit what flows into the pipe first", () => {
    expect(labels("http rollup histogram(status) | ").slice(0, 3)).toEqual(["p95", "quantile", "avg"]);
    expect(labels("http rollup count | ")[0]).toBe("rate");
    expect(complete(contextAt("http rollup histogram(status) | q", 33), schema)[0]).toMatchObject({ insert: "quantile()", caret: 9 });
  });

  it("offers the keywords that fit the place", () => {
    expect(labels("http ")).toEqual(["{", "rollup", "|"]);
    expect(labels("traces ")).toEqual(["{"]);
    expect(labels("http rollup count ")).toEqual(["by", "over", "offset", "|"]);
    expect(labels("http rollup count by service ")).toEqual(["over", "offset", "|"]);
    expect(labels("http rollup count | sum ")).toEqual(["by", "without", "|"]);
    expect(labels("http rollup count | rate ")).toEqual(["per", "|"]);
    expect(labels("(http rollup count) ")).toEqual(["|", "/"]);
    const brace = complete(contextAt("http ", 5), schema)[0]!;
    expect(applyCompletion("http ", contextAt("http ", 5), brace)).toEqual({ query: "http {}", caret: 6 });
  });

  it("lists recent queries and examples in an empty bar, and finds them by any run of letters", () => {
    const history = ["logs{level=error} rollup count", "http rollup count | rate", "metric memory"];
    expect(labels("", { history, recentMax: 2 })).toEqual(["logs{level=error} rollup count", "http rollup count | rate", "http", "traces", "http rollup histogram(status) | p95"]);
    expect(labels("p95", { history })).toEqual(["http rollup histogram(status) | p95"]);
    const c = contextAt("ht", 2);
    const items = complete(c, schema, { history });
    expect(items.map((x) => x.kind)).toEqual(["source", "recent", "example"]);
    expect(applyCompletion("ht", c, items[1]!)).toEqual({ query: "http rollup count | rate", caret: 24 });
    expect(labels("(ht", { history })).toEqual(["http"]);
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

describe("ghostOf", () => {
  const top = (q: string) => {
    const c = contextAt(q, q.length);
    return ghostOf(q, c, complete(c, undefined, {})[0]);
  };
  it("is the rest of the first suggestion", () => {
    expect(top("ht")).toBe("tp");
    expect(top("")).toBe("");
  });

  it("stays away when the suggestion does not continue the letters, or text follows on the line", () => {
    const item = { label: "GET", kind: "value" as const, insert: "GET" };
    expect(ghostOf("http{method=ge", contextAt("http{method=ge", 14), item)).toBe("");
    expect(ghostOf("http{method=GE", contextAt("http{method=GE", 14), item)).toBe("T");
    expect(ghostOf("http{method=GE}", contextAt("http{method=GE}", 14), item)).toBe("");
    expect(ghostOf("http{method=GE\n}", contextAt("http{method=GE\n}", 14), item)).toBe("T");
  });
});

describe("addedRanges", () => {
  const added = (a: string, b: string) => addedRanges(a, b).map(([s, e]) => b.slice(s, e));
  it("finds what a rewrite added", () => {
    expect(added("http rollup count", "http{http_status>=500} rollup count")).toEqual(["{http_status>=500}"]);
    expect(added("http rollup count | rate", "http rollup count by service | rate")).toEqual(["by service"]);
    expect(added("http rollup histogram(total_duration) | p95", "http rollup histogram(total_duration)")).toEqual([]);
    expect(added("", "metric memory")).toEqual(["metric memory"]);
    expect(added("http rollup count", "http rollup count")).toEqual([]);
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

describe("source options", () => {
  const schema = {
    sources: [
      {
        name: "http",
        doc: "Requests",
        rollups: true,
        fields: [{ name: "preview", label: true, values: ["true", "false"], doc: "A deployment preview's request" }],
        options: [{ name: "include_previews", doc: "Also read deployment previews' requests.", example: "http{include_previews} rollup count by preview" }],
      },
      { name: "logs", doc: "Lines", rollups: true, message: true, fields: [] },
    ],
  } as unknown as QlSchema;

  it("offers http{include_previews} in the filter, with its doc and example, and not in other sources", () => {
    const items = complete(contextAt("http{inc", 8), schema);
    expect(items[0]).toMatchObject({ label: "include_previews", kind: "keyword", insert: "include_previews ", example: "http{include_previews} rollup count by preview" });
    expect(items[0]!.doc).toContain("previews");
    expect(complete(contextAt("logs{inc", 8), schema).map((c) => c.label)).not.toContain("include_previews");
    const q = "http{inc";
    expect(applyCompletion(q, contextAt(q, q.length), items[0]!).query).toBe("http{include_previews ");
  });

  it("offers preview's values", () => {
    expect(complete(contextAt("http{preview=", 13), schema).map((c) => c.label)).toEqual(["true", "false"]);
  });
});
