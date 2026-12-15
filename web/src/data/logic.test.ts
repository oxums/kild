import { describe, expect, it } from "vitest";
import { ApiError } from "@/api/api";
import {
  autoWidths,
  badgeOf,
  cellDisplay,
  cellKind,
  cellText,
  columnText,
  confirmKind,
  documentEngine,
  expandable,
  guessEngine,
  historyStep,
  isNumeric,
  objectNoun,
  parseJson,
  problemOf,
  pushHistory,
  quoteArg,
  readCommand,
  redisKeys,
  redisSize,
  redisValueView,
  rowCount,
  rowsToObjects,
  rowText,
  scanPattern,
  sortExtensions,
  starterQuery,
  toCSV,
  toJSON,
  ttlLabel,
} from "./logic";
import type { Extension } from "./types";

describe("badgeOf / confirmKind", () => {
  it("maps classifications to the console badge", () => {
    expect(badgeOf(null).tone).toBe("idle");
    expect(badgeOf({ write: false, dangerous: false })).toMatchObject({ tone: "read", label: "reads" });
    expect(badgeOf({ write: true, dangerous: false, reason: "INSERT adds rows." })).toEqual({ tone: "write", label: "writes", reason: "INSERT adds rows." });
    expect(badgeOf({ write: true, dangerous: true, reason: "TRUNCATE…" })).toMatchObject({ tone: "danger", label: "dangerous", reason: "TRUNCATE…" });
    expect(badgeOf({ write: true, dangerous: true }).reason).toMatch(/destructive/);
  });
  it("asks for the name only when dangerous", () => {
    expect(confirmKind({ write: true, dangerous: true })).toBe("typed");
    expect(confirmKind({ write: true, dangerous: false })).toBe("plain");
    expect(confirmKind(null)).toBe("plain");
  });
});

describe("history", () => {
  it("puts the newest first, dedupes, trims and caps", () => {
    let h: string[] = [];
    h = pushHistory(h, " select 1 ", 3);
    h = pushHistory(h, "select 2", 3);
    h = pushHistory(h, "select 1", 3);
    expect(h).toEqual(["select 1", "select 2"]);
    h = pushHistory(h, "a", 3);
    h = pushHistory(h, "b", 3);
    expect(h).toEqual(["b", "a", "select 1"]);
    expect(pushHistory(h, "   ", 3)).toEqual(h);
    expect(pushHistory(h, "c", 0)).toEqual([]);
  });
  it("steps between the draft (-1) and the oldest entry", () => {
    expect(historyStep(3, -1, 1)).toBe(0);
    expect(historyStep(3, 2, 1)).toBe(2);
    expect(historyStep(3, 0, -1)).toBe(-1);
    expect(historyStep(3, -1, -1)).toBe(-1);
    expect(historyStep(0, -1, 1)).toBe(-1);
  });
});

describe("cells", () => {
  it("classifies and displays values", () => {
    expect(cellKind(null)).toBe("null");
    expect(cellKind(undefined)).toBe("null");
    expect(cellKind(3)).toBe("number");
    expect(cellKind(true)).toBe("bool");
    expect(cellKind({ a: 1 })).toBe("json");
    expect(cellKind([1])).toBe("json");
    expect(cellKind("x")).toBe("string");
    expect(cellDisplay(null, "NULL")).toBe("NULL");
    expect(cellDisplay({ a: [1, 2] }, "NULL")).toBe('{"a":[1,2]}');
    expect(cellDisplay("a\nb", "NULL")).toBe("a↵ b");
    expect(cellDisplay(false, "NULL")).toBe("false");
  });
  it("copies raw text, NULL as empty", () => {
    expect(cellText(null)).toBe("");
    expect(cellText("a\nb")).toBe("a\nb");
    expect(cellText({ x: 1 })).toBe('{"x":1}');
    expect(cellText(1.5)).toBe("1.5");
  });
  it("knows what to expand", () => {
    expect(expandable({})).toBe(true);
    expect(expandable("short")).toBe(false);
    expect(expandable("x".repeat(61))).toBe(true);
    expect(expandable("a\nb")).toBe(true);
    expect(expandable('{"a":1}')).toBe(true);
    expect(expandable(42)).toBe(false);
  });
  it("parses JSON only for objects and arrays", () => {
    expect(parseJson(' {"a":1} ')).toEqual({ a: 1 });
    expect(parseJson("[1]")).toEqual([1]);
    expect(parseJson("{nope}")).toBeUndefined();
    expect(parseJson("42")).toBeUndefined();
  });
  it("right-aligns numeric columns by type or by values", () => {
    expect(isNumeric({ name: "id", type: "int8" }, [], 0)).toBe(true);
    expect(isNumeric({ name: "price", type: "double precision" }, [], 0)).toBe(true);
    expect(isNumeric({ name: "score" }, [[1], [null], [2.5]], 0)).toBe(true);
    expect(isNumeric({ name: "x" }, [[1], ["2"]], 0)).toBe(false);
    expect(isNumeric({ name: "x" }, [[null]], 0)).toBe(false);
    expect(isNumeric({ name: "t", type: "text" }, [[1]], 0)).toBe(true); // values win when the type says nothing numeric
  });
  it("sizes columns within bounds", () => {
    const w = autoWidths([{ name: "id" }, { name: "description" }], [[1, "x".repeat(500)]], 50, 300);
    expect(w[0]).toBe(50);
    expect(w[1]).toBe(300);
  });
});

describe("export", () => {
  const cols = [{ name: "id" }, { name: "name" }, { name: "meta" }];
  const rows = [
    [1, 'Ada "the first", Lovelace', { a: 1 }],
    [2, null, null],
    [3, "line\nbreak", " pad"],
  ];
  it("writes RFC 4180 CSV", () => {
    expect(toCSV(cols, rows)).toBe('id,name,meta\r\n1,"Ada ""the first"", Lovelace","{""a"":1}"\r\n2,,\r\n3,"line\nbreak"," pad"');
  });
  it("writes JSON objects, and a lone document column as documents", () => {
    expect(JSON.parse(toJSON(cols, rows.slice(0, 2)))).toEqual([
      { id: 1, name: 'Ada "the first", Lovelace', meta: { a: 1 } },
      { id: 2, name: null, meta: null },
    ]);
    expect(rowsToObjects([{ name: "document" }], [[{ _id: "x" }]])).toEqual([{ _id: "x" }]);
  });
  it("copies rows as TSV and columns as lines", () => {
    expect(rowText([1, "a\tb", null])).toBe("1\ta b\t");
    expect(columnText(rows, 0)).toBe("1\n2\n3");
  });
});

describe("redis", () => {
  it("labels TTLs", () => {
    expect(ttlLabel(null)).toBe("gone");
    expect(ttlLabel(-1)).toBe("∞");
    expect(ttlLabel(42)).toBe("42s");
    expect(ttlLabel(600)).toBe("10m");
    expect(ttlLabel(7200)).toBe("2h");
    expect(ttlLabel(200000)).toBe("2d");
  });
  it("labels sizes per type", () => {
    expect(redisSize("string", 12)).toBe("12 B");
    expect(redisSize("string", 2048)).toBe("2.0 KB");
    expect(redisSize("hash", 1)).toBe("1 field");
    expect(redisSize("list", 3)).toBe("3 items");
    expect(redisSize("stream", 2)).toBe("2 entries");
    expect(redisSize("zset", null)).toBe("");
  });
  it("shapes a key's value", () => {
    expect(redisValueView({ columns: [{ name: "value" }], rows: [["hi"]], elapsedMs: 1 })).toEqual({ kind: "text", text: "hi" });
    expect(redisValueView({ columns: [{ name: "value" }], rows: [['{"a":1}']], elapsedMs: 1 })).toEqual({ kind: "text", text: '{"a":1}', json: { a: 1 } });
    expect(redisValueView({ columns: [{ name: "field" }, { name: "value" }], rows: [["a", "b"]], elapsedMs: 1 })).toEqual({ kind: "grid" });
  });
  it("reads the key list by column name", () => {
    const r = { columns: [{ name: "key" }, { name: "type" }, { name: "ttl" }, { name: "size" }], rows: [["user:1", "hash", -1, 3], ["gone", "string", null, null]], elapsedMs: 1 };
    expect(redisKeys(r)).toEqual([
      { key: "user:1", type: "hash", ttl: -1, size: 3 },
      { key: "gone", type: "string", ttl: null, size: null },
    ]);
  });
  it("builds scan patterns and read commands", () => {
    expect(scanPattern("")).toBe("*");
    expect(scanPattern("user")).toBe("*user*");
    expect(scanPattern("user:*")).toBe("user:*");
    expect(quoteArg("a b")).toBe('"a b"');
    expect(quoteArg('x"y')).toBe('"x\\"y"');
    expect(readCommand({ key: "s", type: "string" })).toBe("GET s");
    expect(readCommand({ key: "z", type: "zset" })).toBe("ZRANGE z 0 99 WITHSCORES");
    expect(readCommand({ key: "my key", type: "hash" })).toBe('HGETALL "my key"');
    expect(readCommand({ key: "k", type: "weird" })).toBe("TYPE k");
  });
});

describe("objects and engines", () => {
  it("writes a starter query per engine", () => {
    expect(starterQuery("postgres", { schema: "public", name: "users" })).toBe("SELECT * FROM users LIMIT 100;");
    expect(starterQuery("postgres", { schema: "analytics", name: "Events" })).toBe('SELECT * FROM analytics."Events" LIMIT 100;');
    expect(starterQuery("mysql", { schema: "app", name: "order items" }, 5)).toBe("SELECT * FROM app.`order items` LIMIT 5;");
    expect(JSON.parse(starterQuery("mongo", { name: "users" }))).toEqual({ find: "users", filter: {}, limit: 100 });
    expect(starterQuery("", { name: "x" })).toBe("");
    expect(starterQuery("couchdb", { name: "orders" }, 5)).toBe('POST /orders/_find\n{"selector":{},"limit":5}');
    expect(starterQuery("qdrant", { name: "docs" }, 5)).toBe('POST /collections/docs/points/scroll\n{"limit":5,"with_payload":true}');
  });
  it("names objects and views per engine", () => {
    expect(objectNoun("couchdb").many).toBe("Databases");
    expect(objectNoun("qdrant").one).toBe("collection");
    expect(objectNoun("postgres").one).toBe("table");
    expect([documentEngine("couchdb"), documentEngine("qdrant"), documentEngine("redis")]).toEqual([true, true, false]);
  });
  it("formats row estimates", () => {
    expect(rowCount(-1)).toBe("–");
    expect(rowCount(999)).toBe("999");
    expect(rowCount(1240)).toBe("1.2k");
    expect(rowCount(18400)).toBe("18k");
    expect(rowCount(2_500_000)).toBe("2.5m");
  });
  it("guesses the engine from the image or logo", () => {
    expect(guessEngine({ source: { image: "postgres:17" } })).toBe("postgres");
    expect(guessEngine({ source: { image: "pgvector/pgvector:pg17" } })).toBe("postgres");
    expect(guessEngine({ source: { image: "mariadb:11" } })).toBe("mysql");
    expect(guessEngine({ icon: { kind: "svgl", value: "redis" } })).toBe("redis");
    expect(guessEngine({ source: { image: "mongo:8" } })).toBe("mongo");
    expect(guessEngine({ source: { image: "docker.dragonflydb.io/dragonflydb/dragonfly:v2.2.0" } })).toBe("redis");
    expect(guessEngine({ source: { image: "couchdb:3.5" } })).toBe("couchdb");
    expect(guessEngine({ source: { image: "qdrant/qdrant:v1.20.3" } })).toBe("qdrant");
    expect(guessEngine({ source: { image: "scylladb/scylla:2026.1" } })).toBe("");
    expect(guessEngine({ source: { image: "nginx" } })).toBe("");
    expect(guessEngine(undefined)).toBe("");
  });
  it("sorts and filters extensions", () => {
    const xs: Extension[] = [
      { name: "vector", available: false, image: "pgvector/pgvector:pg17" },
      { name: "citext", available: true },
      { name: "plpgsql", available: true, installedVersion: "1.0" },
      { name: "pg_trgm", available: true, comment: "trigram similarity" },
    ];
    expect(sortExtensions(xs, "", true).map((x) => x.name)).toEqual(["plpgsql", "citext", "pg_trgm", "vector"]);
    expect(sortExtensions(xs, "", false).map((x) => x.name)).toEqual(["citext", "pg_trgm", "plpgsql", "vector"]);
    expect(sortExtensions(xs, "TRIGRAM", true).map((x) => x.name)).toEqual(["pg_trgm"]);
  });
});

describe("problemOf", () => {
  it("keeps the server's title and detail", () => {
    expect(problemOf(new ApiError(403, "This statement writes", "Turn on Write mode.", "db_read_only"))).toEqual({ title: "This statement writes", detail: "Turn on Write mode.", code: "db_read_only" });
    expect(problemOf(new Error("boom"))).toEqual({ title: "Something went wrong", detail: "boom" });
    expect(problemOf("x").detail).toBe("x");
  });
});
