import { describe, expect, it } from "vitest";
import { closeMatches, diagramLayout, editDistance, facets, filterHits, findEntry, gridMove, hubSearch, indexHub, reportUrl, searchHub, tagsOf, toggleTag } from "./logic";
import type { HubEntry } from "./types";

const e = (id: string, title: string, more: Partial<HubEntry> = {}): HubEntry => ({ id, title, category: "database", services: [{ key: id, name: title, kind: "database" }], ...more });

const LIST: HubEntry[] = [
  e("postgres", "PostgreSQL", { tags: ["sql", "relational"], description: "The relational database." }),
  e("redis", "Redis", { tags: ["cache", "kv"], description: "In-memory key-value store." }),
  e("mysql", "MySQL", { tags: ["sql", "relational"] }),
  e("n8n", "n8n", { category: "tool", tags: ["automation"], services: [{ key: "n8n", name: "n8n", kind: "service", image: "n8nio/n8n" }, { key: "db", name: "Postgres", kind: "database", image: "postgres:17" }] }),
  e("storefront", "Storefront", { category: "private", private: true, workspaceId: "ws1", workspaceName: "Acme" }),
];

describe("TestUnknownTemplate", () => {
  it("a deep link to an unknown id gives close matches by fuzzy score on id and title", () => {
    expect(closeMatches(LIST, "postgress", 3).map((x) => x.id)).toEqual(["postgres"]);
    expect(closeMatches(LIST, "sql", 3).map((x) => x.id)).toEqual(expect.arrayContaining(["postgres", "mysql"]));
  });

  it("falls back to edit distance on the id when fuzzy finds nothing, capped by the setting's count", () => {
    const near = closeMatches(LIST, "rdeis", 2);
    expect(near).toHaveLength(2);
    expect(near[0]!.id).toBe("redis");
  });

  it("is empty for an empty id or a zero count, and never crashes on an empty list", () => {
    expect(closeMatches(LIST, "", 3)).toEqual([]);
    expect(closeMatches(LIST, "redis", 0)).toEqual([]);
    expect(closeMatches([], "redis", 3)).toEqual([]);
  });

  it("findEntry misses an unknown id, so the sheet shows the not-found view", () => {
    expect(findEntry(LIST, "nope")).toBeUndefined();
    expect(findEntry(LIST, "redis")?.title).toBe("Redis");
  });

  it("findEntry prefers the bundled card, then the current workspace's", () => {
    const list = [...LIST, e("storefront", "Theirs", { private: true, workspaceId: "ws2" })];
    expect(findEntry(list, "storefront", "ws2")?.title).toBe("Theirs");
    expect(findEntry(list, "storefront")?.title).toBe("Storefront");
    expect(findEntry(list, "storefront", "ws1", "ws2")?.title).toBe("Theirs"); // the link names its workspace
    expect(findEntry([e("x", "Mine", { private: true, workspaceId: "ws2" }), e("x", "Bundled")], "x")?.title).toBe("Bundled");
  });
});

describe("editDistance", () => {
  it("counts insertions, deletions and substitutions", () => {
    expect(editDistance("kitten", "sitting")).toBe(3);
    expect(editDistance("", "abc")).toBe(3);
    expect(editDistance("same", "same")).toBe(0);
  });
});

describe("searchHub", () => {
  const docs = indexHub(LIST);
  it("keeps every card in order for an empty query", () => {
    expect(searchHub(docs, "  ").map((h) => h.e.id)).toEqual(LIST.map((x) => x.id));
  });
  it("ranks title hits first and returns their indexes for highlighting", () => {
    const hits = searchHub(docs, "red");
    expect(hits[0]!.e.id).toBe("redis");
    expect(hits[0]!.titleHits).toEqual([0, 1, 2]);
  });
  it("matches tags, service images and the description", () => {
    expect(searchHub(docs, "automation").map((h) => h.e.id)).toEqual(["n8n"]);
    expect(searchHub(docs, "n8nio").map((h) => h.e.id)).toEqual(["n8n"]);
    const mem = searchHub(docs, "in-memory");
    expect(mem.map((h) => h.e.id)).toEqual(["redis"]);
    expect(mem[0]!.descHits).toHaveLength("in-memory".length);
  });
  it("needs every word to match", () => {
    expect(searchHub(docs, "sql cache")).toEqual([]);
  });
});

describe("filters and facets", () => {
  const hits = searchHub(indexHub(LIST), "");
  it("filters by category and every chosen tag", () => {
    expect(filterHits(hits, { cat: "database", tags: ["sql"] }).map((h) => h.e.id)).toEqual(["postgres", "mysql"]);
    expect(filterHits(hits, { tags: ["sql", "cache"] })).toEqual([]);
  });
  it("counts categories under the chosen tags and tags under the chosen category, keeping chosen ones at 0", () => {
    const f = facets(hits, { cat: "tool", tags: ["sql"] }, ["tool", "database"]);
    expect(f.cats).toEqual([
      { value: "tool", count: 0 },
      { value: "database", count: 2 },
    ]);
    expect(f.tags).toEqual([{ value: "sql", count: 0 }]);
    expect(f.total).toBe(2);
  });
  it("round-trips through the URL, dropping empty parts", () => {
    expect(hubSearch("", { tags: [] })).toEqual({});
    const s = hubSearch("pg", { cat: "database", tags: ["sql", "sql", "relational"] });
    expect(s).toEqual({ q: "pg", cat: "database", tags: "sql,relational" });
    expect(tagsOf(s)).toEqual(["sql", "relational"]);
    expect(toggleTag(["a"], "a")).toEqual([]);
    expect(toggleTag(["a"], "b")).toEqual(["a", "b"]);
  });
});

describe("search performance", () => {
  it("filters 500 cards for 100 queries well under the budget", () => {
    const words = ["postgres", "redis", "queue", "cache", "web", "api", "worker", "analytics", "auth", "mail"];
    const many: HubEntry[] = Array.from({ length: 500 }, (_, i) => {
      const w = words[i % words.length]!;
      return e(`${w}-${i}`, `${w[0]!.toUpperCase()}${w.slice(1)} starter ${i}`, {
        category: ["database", "tool", "starter", "cms"][i % 4]!,
        tags: [w, words[(i + 3) % words.length]!],
        description: `A ${w} template number ${i} with sensible defaults for small teams.`,
        services: [
          { key: "app", name: `${w} app`, kind: "service", image: `ghcr.io/acme/${w}:${i}` },
          { key: "db", name: "Postgres", kind: "database", image: "postgres:17" },
        ],
      });
    });
    const docs = indexHub(many);
    const queries = Array.from({ length: 100 }, (_, i) => ["p", "po", "pos", "redis st", "web api", "ghcr", "small", "xyz", "auth 42", "an"][i % 10]!);
    const t0 = performance.now();
    let n = 0;
    for (const q of queries) n += filterHits(searchHub(docs, q), { tags: [] }).length + facets(searchHub(docs, q), { tags: [] }, []).total;
    const ms = performance.now() - t0;
    expect(n).toBeGreaterThan(0);
    // ~4 ms a query on a laptop; the budget leaves room for slow CI machines.
    expect(ms).toBeLessThan(2000);
  });
});

describe("gridMove", () => {
  // 3 columns, 7 cards:  0 1 2 / 3 4 5 / 6
  it("moves by one and by a row, holding at the edges", () => {
    expect(gridMove(0, "ArrowLeft", 3, 7)).toBe(0);
    expect(gridMove(2, "ArrowRight", 3, 7)).toBe(3);
    expect(gridMove(6, "ArrowRight", 3, 7)).toBe(6);
    expect(gridMove(1, "ArrowDown", 3, 7)).toBe(4);
    expect(gridMove(1, "ArrowUp", 3, 7)).toBe(1);
  });
  it("lands on the last card from above a shorter last row", () => {
    expect(gridMove(5, "ArrowDown", 3, 7)).toBe(6);
    expect(gridMove(6, "ArrowDown", 3, 7)).toBe(6);
  });
  it("Home and End go to the row's ends, with Ctrl to the grid's", () => {
    expect(gridMove(4, "Home", 3, 7)).toBe(3);
    expect(gridMove(4, "End", 3, 7)).toBe(5);
    expect(gridMove(6, "End", 3, 7)).toBe(6);
    expect(gridMove(4, "Home", 3, 7, true)).toBe(0);
    expect(gridMove(0, "End", 3, 7, true)).toBe(6);
  });
  it("ignores other keys and empty grids", () => {
    expect(gridMove(0, "Enter", 3, 7)).toBeNull();
    expect(gridMove(0, "ArrowRight", 3, 0)).toBeNull();
  });
});

describe("diagramLayout", () => {
  it("puts entry points left and dependencies right, ignoring unknown keys and cycles", () => {
    const l = diagramLayout([
      { key: "web", name: "web", kind: "service", dependsOn: ["api", "ghost"] },
      { key: "api", name: "api", kind: "service", dependsOn: ["db"] },
      { key: "db", name: "db", kind: "database", dependsOn: ["api"] },
    ]);
    const col = Object.fromEntries(l.nodes.map((n) => [n.s.key, n.col]));
    expect(col.web).toBe(0);
    expect(col.api).toBeGreaterThan(col.web!);
    expect(l.edges).toHaveLength(3);
    expect(l.cols).toBeLessThanOrEqual(3);
  });
  it("lays out services without dependencies in one column", () => {
    const l = diagramLayout([
      { key: "a", name: "a", kind: "service" },
      { key: "b", name: "b", kind: "service" },
    ]);
    expect(l).toMatchObject({ cols: 1, rows: 2 });
  });
});

describe("reportUrl", () => {
  it("is null without a configured URL", () => {
    expect(reportUrl("  ", LIST[0]!)).toBeNull();
  });
  it("URL-encodes the title and a body with the id and the error", () => {
    const u = new URL(reportUrl("https://github.com/acme/kild/issues/new", { id: "old", title: "Old & broken", broken: { what: "Old doesn't load", why: "bad yaml", fix: "fix it" } })!);
    expect(u.searchParams.get("title")).toBe("Template old is broken");
    expect(u.searchParams.get("body")).toContain("Template: Old & broken (old)");
    expect(u.searchParams.get("body")).toContain("Error: Old doesn't load: bad yaml");
    expect(reportUrl("https://x.test/new?labels=t", LIST[0]!)).toMatch(/^https:\/\/x\.test\/new\?labels=t&title=/);
  });
});
