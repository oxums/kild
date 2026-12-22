// The in-browser database backend (?mock=1), faithful to core/api/ops_db.go:
// a database view per database resource, tables with generated rows for
// Postgres and MySQL, keys of every type for Redis, documents for MongoDB,
// classify rules mirroring core/dbx (classifyMock below), writes refused in
// Read-only mode with the server's problem, the Postgres extensions list
// (pgvector, PostGIS and TimescaleDB need another image) and PgBouncer pooling
// staged through the MockServer, so a "<db>-pooler" node appears on the canvas.
//
// Try: DROP TABLE orders (asks for the name typed), FLUSHALL in Redis,
// {"drop":"posts"} in Mongo, SELECT * FROM nope (a query error), and turning
// pgvector on (stages an image switch).
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import type { DatabaseApi } from "@/data/api";
import { majorOf, repoOf, riskOf, validImage } from "@/data/image-switch";
import type { BrowseRequest, Classification, Column, DatabaseImages, DatabaseView, DBReference, DbObject, Engine, Extension, ImageChoice, PoolingView, QueryOutput, Result, TypeChoice } from "@/data/types";
import { getSetting } from "@/settings/store";
import { mockServer } from "./index";
import type { MockServer } from "./server";

// ---------------------------------------------------------------- classify (mirrors core/dbx)

const fail = (status: number, code: string, title: string, detail: string) => new ApiError(status, title, detail, code);

const WRITE_REASONS: Record<string, string> = {
  INSERT: "INSERT adds rows.",
  REPLACE: "REPLACE adds or overwrites rows.",
  MERGE: "MERGE inserts, updates or deletes rows.",
  UPDATE: "UPDATE changes rows.",
  DELETE: "DELETE removes rows.",
  CREATE: "CREATE adds a new object to the schema.",
  ALTER: "ALTER changes the schema.",
  COPY: "COPY moves data in or out of a table.",
  CALL: "CALL runs a procedure, which may change data.",
  DO: "DO runs a code block, which may change data.",
  SET: "SET changes session or server settings.",
  VACUUM: "VACUUM rewrites table storage.",
  ANALYZE: "ANALYZE updates planner statistics.",
};
const READ_VERBS = new Set(["SELECT", "WITH", "SHOW", "VALUES", "TABLE", "DESCRIBE", "DESC"]);

/** SQL text without comments and string literals, upper-cased words kept. */
function sqlWords(text: string): string {
  return text
    .replace(/--[^\n]*/g, " ")
    .replace(/\/\*[\s\S]*?\*\//g, " ")
    .replace(/'(?:[^']|'')*'/g, "''")
    .replace(/"(?:[^"]|"")*"/g, '""')
    .toUpperCase();
}

export function sqlStatements(text: string): string[] {
  return sqlWords(text)
    .split(";")
    .map((s) => s.trim())
    .filter(Boolean);
}

function classifySQL(text: string): Classification {
  const stmts = sqlStatements(text);
  if (!stmts.length) return { write: true, dangerous: false, reason: "Kild can't tell what this statement does, so it treats it as a write." };
  const out: Classification = { write: false, dangerous: false };
  for (const s of stmts) {
    const c = classifyStmt(s);
    if (c.write) out.write = true;
    if (c.dangerous && !out.dangerous) Object.assign(out, { dangerous: true, reason: c.reason });
    else if (!out.reason && c.reason) out.reason = c.reason;
  }
  return out;
}

function classifyStmt(s: string): Classification {
  const kw = /^[A-Z_]+/.exec(s)?.[0] ?? "";
  const has = (w: string) => new RegExp(`\\b${w}\\b`).test(s);
  if (READ_VERBS.has(kw)) {
    if (/\b(INSERT|UPDATE|DELETE)\b/.test(s)) return { write: true, dangerous: false, reason: "This query changes rows inside a WITH clause." };
    if (/\bFOR\s+(UPDATE|NO\s+KEY\s+UPDATE)\b/.test(s)) return { write: true, dangerous: false, reason: "SELECT … FOR UPDATE locks the rows it reads, so it needs Write mode." };
    if (/\bINTO\b/.test(s) && kw === "SELECT") return { write: true, dangerous: false, reason: "SELECT … INTO creates a table or writes a file or variable." };
    return { write: false, dangerous: false };
  }
  if (kw === "EXPLAIN") return has("ANALYZE") ? { write: true, dangerous: false, reason: "EXPLAIN ANALYZE runs the statement it explains." } : { write: false, dangerous: false };
  if (kw === "UPDATE" || kw === "DELETE") {
    if (has("WHERE")) return { write: true, dangerous: false, reason: WRITE_REASONS[kw] };
    return { write: true, dangerous: true, reason: kw === "DELETE" ? "DELETE without WHERE removes every row in the table." : "UPDATE without WHERE changes every row in the table." };
  }
  if (kw === "DROP") {
    const obj = (/^DROP\s+([A-Z]+)/.exec(s)?.[1] ?? "OBJECT").toLowerCase();
    const reason =
      obj === "table" ? "DROP TABLE removes the table and all its rows." : obj === "database" || obj === "schema" ? `DROP ${obj.toUpperCase()} removes the ${obj} and everything in it.` : `DROP ${obj.toUpperCase()} removes the ${obj} permanently.`;
    return { write: true, dangerous: true, reason };
  }
  if (kw === "TRUNCATE") return { write: true, dangerous: true, reason: "TRUNCATE removes every row in the table at once." };
  if (kw === "GRANT" || kw === "REVOKE") return { write: true, dangerous: true, reason: `${kw} changes who can read or change data.` };
  if (kw === "ALTER" && /\b(DROP|DISCARD)\b/.test(s)) return { write: true, dangerous: true, reason: "ALTER … DROP removes part of the object (a column, constraint or partition) and the data in it." };
  return { write: true, dangerous: false, reason: WRITE_REASONS[kw] ?? "Kild can't tell what this statement does, so it treats it as a write." };
}

/** Splits a redis-cli command line (double and single quotes). */
export function redisArgs(text: string): string[] | null {
  const line = text.trim();
  const out: string[] = [];
  const re = /\s*(?:"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)'|([^\s"']+))(?=\s|$)/y;
  let m: RegExpExecArray | null;
  while (re.lastIndex < line.length && (m = re.exec(line))) out.push(m[1] !== undefined ? m[1].replace(/\\(.)/g, "$1") : (m[2] ?? m[3]!));
  return line.slice(re.lastIndex).trim() ? null : out; // an unclosed quote stops the match early
}

const REDIS_READ = new Set("GET MGET GETRANGE STRLEN EXISTS TYPE TTL PTTL KEYS SCAN RANDOMKEY DBSIZE HGET HMGET HGETALL HKEYS HVALS HLEN HEXISTS HSCAN LRANGE LINDEX LLEN SMEMBERS SISMEMBER SCARD SSCAN ZRANGE ZRANGEBYSCORE ZREVRANGE ZRANK ZSCORE ZCARD ZCOUNT ZSCAN XRANGE XREVRANGE XLEN XINFO PING ECHO INFO TIME COMMAND MEMORY OBJECT".split(" "));
const REDIS_DANGEROUS: Record<string, string> = {
  FLUSHALL: "FLUSHALL deletes every key in every database.",
  FLUSHDB: "FLUSHDB deletes every key in this database.",
  SHUTDOWN: "SHUTDOWN stops the Redis server.",
  SWAPDB: "SWAPDB swaps the contents of two databases for every client.",
  DEBUG: "DEBUG can crash or freeze the server.",
  REPLICAOF: "REPLICAOF makes this server a replica and replaces its data with the primary's.",
  MIGRATE: "MIGRATE moves keys to another server and deletes them here.",
  RESTORE: "RESTORE can overwrite a key with a serialized value.",
};

function classifyRedis(text: string): Classification {
  const args = redisArgs(text.trim());
  if (!args?.length) return { write: true, dangerous: false, reason: "Kild can't read this command line, so it treats it as a write." };
  const name = args[0]!.toUpperCase();
  if (REDIS_DANGEROUS[name]) return { write: true, dangerous: true, reason: REDIS_DANGEROUS[name] };
  if (name === "DEL" || name === "UNLINK") {
    const glob = args.slice(1).find((k) => /[*?[]/.test(k));
    if (glob) return { write: true, dangerous: true, reason: `${name} doesn't expand patterns: it deletes only a key literally named "${glob}". To delete matching keys, find them with SCAN MATCH first.` };
    return { write: true, dangerous: false, reason: `${name} deletes keys.` };
  }
  if (name === "CONFIG" && args[1]?.toUpperCase() === "GET") return { write: false, dangerous: false };
  if (REDIS_READ.has(name)) return { write: false, dangerous: false };
  return { write: true, dangerous: false, reason: `${name} changes data or server state.` };
}

const MONGO_READ = new Set(["find", "aggregate", "count", "countdocuments", "distinct", "listcollections", "listindexes", "dbstats", "collstats", "explain", "ping", "buildinfo"]);
const empty = (v: unknown) => v === undefined || v === null || (typeof v === "object" && !Array.isArray(v) && !Object.keys(v as object).length);

function classifyMongo(text: string): Classification {
  let d: Record<string, unknown>;
  try {
    d = JSON.parse(text) as Record<string, unknown>;
  } catch {
    return { write: true, dangerous: false, reason: "Kild can't read this command document, so it treats it as a write." };
  }
  if (!d || typeof d !== "object" || Array.isArray(d)) return { write: true, dangerous: false, reason: "Kild can't read this command document, so it treats it as a write." };
  const name = Object.keys(d).find((k) => k !== "$db");
  if (!name) return { write: true, dangerous: false, reason: "The command document names no command." };
  const coll = String(d[name]);
  const lname = name.toLowerCase();
  if (MONGO_READ.has(lname)) {
    if (lname === "aggregate" && /"\$(out|merge)"/.test(text)) return { write: true, dangerous: false, reason: "aggregate with $out or $merge writes its results into a collection." };
    return { write: false, dangerous: false };
  }
  if (lname === "drop") return { write: true, dangerous: true, reason: `drop removes the collection "${coll}" and all its documents.` };
  if (lname === "dropdatabase") return { write: true, dangerous: true, reason: "dropDatabase removes the database and every collection in it." };
  if (lname === "delete") {
    const dels = (d.deletes as { q?: unknown; limit?: unknown }[] | undefined) ?? [];
    if (dels.some((x) => empty(x?.q) && String(x?.limit) !== "1")) return { write: true, dangerous: true, reason: `delete with an empty filter removes every document in "${coll}".` };
    return { write: true, dangerous: false, reason: "delete removes documents." };
  }
  if (lname === "update") {
    const ups = (d.updates as { q?: unknown; multi?: unknown }[] | undefined) ?? [];
    if (ups.some((x) => empty(x?.q) && x?.multi === true)) return { write: true, dangerous: true, reason: `update with an empty filter and multi changes every document in "${coll}".` };
    return { write: true, dangerous: false, reason: "update changes documents." };
  }
  return { write: true, dangerous: false, reason: `${name} changes data or server state.` };
}

export function classifyMock(engine: Engine, text: string): Classification {
  switch (engine) {
    case "postgres":
    case "mysql":
      return classifySQL(text);
    case "redis":
      return classifyRedis(text);
    case "mongo":
      return classifyMongo(text);
  }
  return { write: true, dangerous: false, reason: `Kild doesn't know the engine "${engine}", so it treats the statement as a write.` };
}

// ---------------------------------------------------------------- data

/** Deterministic pseudo-random in [0,1) for (seed, i). */
function rnd(seed: number, i: number): number {
  let h = (seed * 374761393 + i * 668265263) | 0;
  h = Math.imul(h ^ (h >>> 13), 1274126177);
  return ((h ^ (h >>> 16)) >>> 0) / 2 ** 32;
}
const pick = <T>(xs: readonly T[], r: number) => xs[Math.floor(r * xs.length)]!;
const FIRST = ["Ada", "Linus", "Grace", "Ken", "Margaret", "Dennis", "Barbara", "Alan", "Radia", "Guido", "Yukihiro", "Anders", "Sophie", "Bjarne"];
const LAST = ["Lovelace", "Torvalds", "Hopper", "Thompson", "Hamilton", "Ritchie", "Liskov", "Turing", "Perlman", "van Rossum", "Matsumoto", "Hejlsberg", "Wilson"];
const T0 = Date.parse("2026-01-01T00:00:00Z");
const iso = (t: number) => new Date(t).toISOString();

interface Table {
  schema: string;
  name: string;
  kind: "table" | "view";
  rows: number;
  columns: Column[];
  row: (i: number) => unknown[];
}

function sqlTables(mysql: boolean): Table[] {
  const sch = mysql ? "app" : "public";
  const t = (pg: string, my: string) => (mysql ? my : pg);
  const user = (i: number) => {
    const f = pick(FIRST, rnd(1, i));
    const l = pick(LAST, rnd(2, i));
    return [
      i + 1,
      `${f}.${l}${i}`.toLowerCase().replace(/\s/g, "") + "@example.com",
      `${f} ${l}`,
      pick(["free", "free", "pro", "team"], rnd(3, i)),
      iso(T0 + Math.floor(rnd(4, i) * 300) * 86_400_000),
      rnd(5, i) < 0.2 ? null : iso(T0 + 300 * 86_400_000 + Math.floor(rnd(6, i) * 40) * 3_600_000),
      { theme: pick(["dark", "light", "system"], rnd(7, i)), notifications: rnd(8, i) > 0.3, beta: rnd(9, i) > 0.8 ? ["new-canvas", "ai"] : [] },
    ];
  };
  return [
    {
      schema: sch,
      name: "users",
      kind: "table",
      rows: 1240,
      columns: [
        { name: "id", type: t("int8", "bigint") },
        { name: "email", type: t("text", "varchar") },
        { name: "name", type: t("text", "varchar") },
        { name: "plan", type: t("text", "enum") },
        { name: "created_at", type: t("timestamptz", "datetime") },
        { name: "last_login", type: t("timestamptz", "datetime") },
        { name: "settings", type: t("jsonb", "json") },
      ],
      row: user,
    },
    {
      schema: sch,
      name: "orders",
      kind: "table",
      rows: 5320,
      columns: [
        { name: "id", type: t("int8", "bigint") },
        { name: "user_id", type: t("int8", "bigint") },
        { name: "total", type: "numeric" },
        { name: "status", type: t("text", "varchar") },
        { name: "created_at", type: t("timestamptz", "datetime") },
        { name: "items", type: t("jsonb", "json") },
      ],
      row: (i) => [
        i + 1,
        1 + Math.floor(rnd(11, i) * 1240),
        Math.round(rnd(12, i) * 40000) / 100,
        pick(["paid", "paid", "paid", "refunded", "pending", "failed"], rnd(13, i)),
        iso(T0 + Math.floor(rnd(14, i) * 340 * 86_400_000)),
        Array.from({ length: 1 + Math.floor(rnd(15, i) * 3) }, (_, k) => ({ sku: `SKU-${100 + Math.floor(rnd(16 + k, i) * 48)}`, qty: 1 + Math.floor(rnd(20 + k, i) * 4) })),
      ],
    },
    {
      schema: sch,
      name: "products",
      kind: "table",
      rows: 48,
      columns: [
        { name: "id", type: t("int4", "int") },
        { name: "sku", type: t("text", "varchar") },
        { name: "title", type: t("text", "varchar") },
        { name: "price", type: "numeric" },
        { name: "stock", type: t("int4", "int") },
        { name: "description", type: "text" },
      ],
      row: (i) => [
        i + 1,
        `SKU-${100 + i}`,
        `${pick(["Ergonomic", "Rustic", "Sleek", "Handmade", "Smart"], rnd(31, i))} ${pick(["Chair", "Lamp", "Keyboard", "Mug", "Desk", "Backpack"], rnd(32, i))}`,
        Math.round(rnd(33, i) * 20000) / 100,
        Math.floor(rnd(34, i) * 500),
        rnd(35, i) < 0.15 ? null : "A long description to show how the grid truncates text and how double-clicking a cell opens it in full.\nIt even has a second line.",
      ],
    },
    {
      schema: sch,
      name: "active_users",
      kind: "view",
      rows: -1,
      columns: [
        { name: "id", type: t("int8", "bigint") },
        { name: "email", type: "text" },
        { name: "last_login", type: t("timestamptz", "datetime") },
      ],
      row: (i) => {
        const u = user(i);
        return [u[0], u[1], u[5] ?? iso(T0)];
      },
    },
    ...(mysql
      ? []
      : [
          {
            schema: "analytics",
            name: "events",
            kind: "table" as const,
            rows: 18_400,
            columns: [
              { name: "id", type: "uuid" },
              { name: "name", type: "text" },
              { name: "user_id", type: "int8" },
              { name: "at", type: "timestamptz" },
              { name: "props", type: "jsonb" },
            ],
            row: (i: number) => [
              `${Math.floor(rnd(41, i) * 2 ** 32).toString(16).padStart(8, "0")}-4b1e-8c2d-${i.toString(16).padStart(12, "0")}`,
              pick(["page_view", "signup", "checkout", "search", "deploy"], rnd(42, i)),
              rnd(43, i) < 0.1 ? null : 1 + Math.floor(rnd(44, i) * 1240),
              iso(T0 + i * 1_700_000),
              { path: pick(["/", "/pricing", "/docs", "/dashboard"], rnd(45, i)), ms: Math.floor(rnd(46, i) * 900) },
            ],
          },
        ]),
  ];
}

type RedisValue = { type: "string"; v: string } | { type: "hash"; v: Record<string, string> } | { type: "list"; v: string[] } | { type: "set"; v: string[] } | { type: "zset"; v: [string, number][] } | { type: "stream"; v: [string, Record<string, string>][] };
type RedisDb = Record<string, RedisValue & { ttl: number }>;

function redisSeed(): RedisDb {
  const db: RedisDb = {};
  for (let i = 1; i <= 40; i++) db[`user:${i}`] = { type: "hash", ttl: -1, v: { name: `${pick(FIRST, rnd(1, i))} ${pick(LAST, rnd(2, i))}`, plan: pick(["free", "pro"], rnd(3, i)), visits: String(Math.floor(rnd(4, i) * 900)) } };
  for (let i = 0; i < 12; i++) db[`session:${Math.floor(rnd(5, i) * 2 ** 32).toString(16)}`] = { type: "string", ttl: 60 + Math.floor(rnd(6, i) * 86_000), v: JSON.stringify({ userId: 1 + i, csrf: Math.floor(rnd(7, i) * 2 ** 32).toString(36), createdAt: iso(T0 + i * 3_600_000) }) };
  db["cache:homepage"] = { type: "string", ttl: 240, v: JSON.stringify({ hero: { title: "Ship faster", cta: "Start" }, posts: [{ id: 1, title: "Hello" }, { id: 2, title: "Pooling" }] }) };
  db["counter:visits"] = { type: "string", ttl: -1, v: "184467" };
  db["greeting"] = { type: "string", ttl: -1, v: "Hello from Redis!\nA second line." };
  db["queue:emails"] = { type: "list", ttl: -1, v: Array.from({ length: 30 }, (_, i) => JSON.stringify({ to: `user${i}@example.com`, template: pick(["welcome", "reset", "invoice"], rnd(8, i)) })) };
  db["tags:popular"] = { type: "set", ttl: -1, v: ["postgres", "redis", "docker", "kild", "bun", "go", "react"] };
  db["leaderboard"] = { type: "zset", ttl: -1, v: Array.from({ length: 25 }, (_, i): [string, number] => [`player:${i + 1}`, Math.round(rnd(9, i) * 100000) / 10]).sort((a, b) => a[1] - b[1]) };
  db["events"] = { type: "stream", ttl: -1, v: Array.from({ length: 20 }, (_, i): [string, Record<string, string>] => [`${T0 + i * 1000}-0`, { kind: pick(["login", "deploy", "error"], rnd(10, i)), user: String(1 + i) }]) };
  db["feature:flags"] = { type: "hash", ttl: -1, v: { newCanvas: "on", aiAssist: "off", darkMode: "on" } };
  return db;
}

type MongoDb = Record<string, Record<string, unknown>[]>;
function mongoSeed(): MongoDb {
  const oid = (i: number) => (0x65a1b2c3 + i).toString(16) + "a1b2c3d4e5f6a7b8".slice(0, 16);
  return {
    users: Array.from({ length: 64 }, (_, i) => ({
      _id: oid(i),
      email: `${pick(FIRST, rnd(1, i)).toLowerCase()}${i}@example.com`,
      profile: { name: `${pick(FIRST, rnd(1, i))} ${pick(LAST, rnd(2, i))}`, age: 18 + Math.floor(rnd(3, i) * 50), address: { city: pick(["Turin", "Berlin", "Austin", "Kyoto"], rnd(4, i)), zip: String(10000 + i) } },
      roles: rnd(5, i) > 0.85 ? ["admin", "user"] : ["user"],
      active: rnd(6, i) > 0.2,
      createdAt: iso(T0 + i * 86_400_000),
    })),
    posts: Array.from({ length: 30 }, (_, i) => ({ _id: oid(1000 + i), title: `Post ${i + 1}`, author: oid(Math.floor(rnd(7, i) * 64)), tags: ["news", "dev"].slice(0, 1 + (i % 2)), comments: Array.from({ length: i % 4 }, (_c, k) => ({ by: oid(k), text: "Nice one!" })) })),
    audit_log: Array.from({ length: 120 }, (_, i) => ({ _id: oid(2000 + i), action: pick(["login", "update", "delete"], rnd(8, i)), at: iso(T0 + i * 600_000), meta: { ip: `10.0.0.${i % 250}` } })),
  };
}

const EXTENSIONS: Omit<Extension, "available">[] = [
  { name: "plpgsql", defaultVersion: "1.0", installedVersion: "1.0", comment: "PL/pgSQL procedural language" },
  { name: "pg_stat_statements", defaultVersion: "1.11", comment: "track planning and execution statistics of all SQL statements executed" },
  { name: "pgcrypto", defaultVersion: "1.3", comment: "cryptographic functions" },
  { name: "uuid-ossp", defaultVersion: "1.1", comment: "generate universally unique identifiers (UUIDs)" },
  { name: "citext", defaultVersion: "1.6", comment: "data type for case-insensitive character strings" },
  { name: "hstore", defaultVersion: "1.8", comment: "data type for storing sets of (key, value) pairs" },
  { name: "pg_trgm", defaultVersion: "1.6", comment: "text similarity measurement and index searching based on trigrams" },
  { name: "btree_gin", defaultVersion: "1.3", comment: "support for indexing common datatypes in GIN" },
  { name: "unaccent", defaultVersion: "1.1", comment: "text search dictionary that removes accents" },
  { name: "ltree", defaultVersion: "1.3", comment: "data type for hierarchical tree-like structures" },
  { name: "postgres_fdw", defaultVersion: "1.1", comment: "foreign-data wrapper for remote PostgreSQL servers" },
  { name: "tablefunc", defaultVersion: "1.0", comment: "functions that manipulate whole tables, including crosstab" },
];
const VARIANTS = [
  { name: "vector", title: "pgvector", image: "pgvector/pgvector:pg${MAJOR}", repo: "pgvector/pgvector", defaultVersion: "0.8.0", comment: "vector data type and ivfflat and hnsw access methods" },
  { name: "postgis", title: "PostGIS", image: "postgis/postgis:${MAJOR}-3.5", repo: "postgis/postgis", defaultVersion: "3.5.2", comment: "PostGIS geometry and geography spatial types and functions" },
  { name: "timescaledb", title: "TimescaleDB", image: "timescale/timescaledb:latest-pg${MAJOR}", repo: "timescale/timescaledb", defaultVersion: "2.19.0", comment: "Enables scalable inserts and complex queries for time-series data" },
];

// ---------------------------------------------------------------- state

interface State {
  /** Extensions installed per database (name → version). */
  ext: Record<string, Record<string, string>>;
  /** SQL tables dropped, emptied, or created per database. */
  dropped: Record<string, string[]>;
  emptied: Record<string, string[]>;
  created: Record<string, Record<string, Column[]>>;
  redis: Record<string, RedisDb>;
  mongo: Record<string, MongoDb>;
  /** The pooler resource id of each database. */
  poolers: Record<string, string>;
}

export function engineOfImage(image: string | undefined): Engine {
  const s = image ?? "";
  if (/postgres|postgis|timescale|pgvector/i.test(s)) return "postgres";
  if (/mysql|mariadb|percona/i.test(s)) return "mysql";
  if (/redis|valkey|keydb/i.test(s)) return "redis";
  if (/mongo|ferretdb/i.test(s)) return "mongo";
  return "";
}

const tag = (img: string) => (/:([^@/]+)(@|$)/.exec(img)?.[1] ?? "latest");

// The bundled database templates the image switch knows (templates/*.yaml): engine, repositories, notes, what they export.
const DB_TEMPLATES = [
  { id: "postgres", title: "PostgreSQL", engine: "postgres", icon: "postgresql", image: "postgres:17", repos: { postgres: "The official image.", "pgvector/pgvector": "Adds pgvector, vector similarity search for embeddings.", "postgis/postgis": "Adds PostGIS, geographic types, indexes and functions.", "timescale/timescaledb": "Adds TimescaleDB, time-series hypertables and compression." } as Record<string, string>, keys: ["PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "DATABASE_URL", "DATABASE_UNPOOLED_URL", "POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB"] },
  { id: "redis", title: "Redis", engine: "redis", icon: "redis", image: "redis:8", repos: { redis: "In-memory key-value store for caches, queues and sessions." }, keys: ["REDISHOST", "REDISPORT", "REDISUSER", "REDISPASSWORD", "REDIS_URL", "REDIS_PASSWORD"] },
  { id: "mysql", title: "MySQL", engine: "mysql", icon: "mysql", image: "mysql:8.4", repos: { mysql: "The popular open-source relational database." }, keys: ["MYSQLHOST", "MYSQLPORT", "MYSQLUSER", "MYSQLPASSWORD", "MYSQLDATABASE", "MYSQL_URL", "DATABASE_URL", "MYSQL_ROOT_PASSWORD", "MYSQL_DATABASE"] },
  { id: "mariadb", title: "MariaDB", engine: "mysql", icon: "mariadb", image: "mariadb:12.3", repos: { mariadb: "The community-developed fork of MySQL." }, keys: ["MYSQLHOST", "MYSQLPORT", "MYSQLUSER", "MYSQLPASSWORD", "MYSQLDATABASE", "MYSQL_URL", "DATABASE_URL", "MARIADB_ROOT_PASSWORD", "MARIADB_DATABASE"] },
  { id: "valkey", title: "Valkey", engine: "redis", icon: "", image: "valkey/valkey:8", repos: { "valkey/valkey": "Open-source (BSD) Redis fork; the same protocol and REDIS_URL." }, keys: ["REDISHOST", "REDISPORT", "REDISUSER", "REDISPASSWORD", "REDIS_URL", "REDIS_PASSWORD"] },
  { id: "mongo", title: "MongoDB", engine: "mongo", icon: "mongodb", image: "mongo:8", repos: { mongo: "The document database." }, keys: ["MONGOHOST", "MONGOPORT", "MONGOUSER", "MONGOPASSWORD", "MONGO_URL"] },
];
const extImage = (repo: string, cur: string) => VARIANTS.find((x) => x.repo === repo)?.image.replace("${MAJOR}", majorOf(cur) || "17");

/** What GET …/database/images answers for a resource (mirrors core/api/ops_db_image.go). */
export function mockImages(r: Resource, others: { id: string; name: string; vars: { name: string; value?: string }[] }[]): DatabaseImages {
  const cur = r.source?.image ?? "";
  const repo = repoOf(cur);
  const own = DB_TEMPLATES.find((t) => repo in t.repos);
  const engine = own?.engine ?? engineOfImage(cur);
  const references: DBReference[] = [];
  const quoted = r.name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const ref = new RegExp(String.raw`\$\{\{\s*` + quoted + String.raw`\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`, "gi");
  for (const o of others) for (const v of o.vars) for (const m of (v.value ?? "").matchAll(ref)) references.push({ resourceId: o.id, resource: o.name, variable: v.name, key: m[1]! });
  const images: ImageChoice[] = [];
  if (own) {
    for (const [rp, note] of Object.entries(own.repos)) {
      const current = rp === repo;
      const image = current ? cur : (extImage(rp, cur) ?? `${rp}:${majorOf(cur) || tag(own.image)}`);
      images.push({ image, repo: rp, templateId: own.id, title: own.title, note, current, risk: majorOf(image) === majorOf(cur) ? "none" : "major" });
    }
    for (const t of DB_TEMPLATES) if (t !== own && t.engine === engine) images.push({ image: t.image, repo: repoOf(t.image), templateId: t.id, title: t.title, note: Object.values(t.repos)[0], risk: "product" });
  }
  const types: TypeChoice[] = DB_TEMPLATES.filter((t) => t.engine !== engine).map((t) => ({
    templateId: t.id,
    title: t.title,
    engine: t.engine,
    icon: t.icon ? { kind: "svgl", value: t.icon } : { kind: "lucide", value: "database-zap", color: "#6983ff" },
    breaks: references.filter((x) => !t.keys.includes(x.key) && !x.key.startsWith("KILD_") && !x.key.startsWith("RAILWAY_")),
  }));
  return { image: cur, repo, tag: tag(cur), major: majorOf(cur), templateId: own?.id, engine, images, types, references, volumes: (r.volumes ?? []).map((v) => v.name) };
}

let instance: DatabaseApi | null = null;

export function mockDatabase(): DatabaseApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockDatabase(server));
}

export function createMockDatabase(server: MockServer): DatabaseApi {
  const holder = server.state as typeof server.state & { database?: State };
  const st = (): State => (holder.database ??= { ext: {}, dropped: {}, emptied: {}, created: {}, redis: {}, mongo: {}, poolers: {} });
  const save = () => server.persist();

  async function call<T>(fn: () => T): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await new Promise((r) => setTimeout(r, lo + Math.random() * Math.max(0, hi - lo)));
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    return fn();
  }

  // A restored copy (rst_…, src/backups/pitr) shows its source's tables, without what was dropped there since.
  const copies = server.state as { backups?: { restores: { id: string; sourceResourceId: string }[] } };
  const find = (id: string) => {
    const rid = (id.startsWith("rst_") && copies.backups?.restores.find((r) => r.id === id)?.sourceResourceId) || id;
    const { envId, resource } = server.findResource(rid);
    const r = server.draftResources(envId).find((x) => x.id === rid) ?? resource;
    return { envId, r };
  };
  const engineOf = (r: Resource): Engine => (r.kind === "database" || engineOfImage(r.source?.image) ? engineOfImage(r.source?.image) : "");

  function open(rid: string): { envId: string; r: Resource; engine: Engine } {
    const { envId, r } = find(rid);
    const engine = engineOf(r);
    if (!engine) throw fail(422, "not_a_database", "Kild can't open this one", `${r.name} runs "${r.source?.image ?? ""}", which isn't an engine the explorer knows (Postgres, MySQL/MariaDB, Redis/Valkey, MongoDB). Deploy it from a database template, or use a client through \`kild connect\`.`);
    if (!rid.startsWith("rst_") && server.headResource(rid)?.status?.state !== "active")
      throw fail(409, "database_not_running", `${r.name} isn't running`, "The explorer connects to the running database, and there is none. Deploy it (Review › Deploy in the canvas bar) or wake it, then try again.");
    return { envId, r, engine };
  }

  // ---- SQL ----
  const tables = (rid: string, engine: Engine): Table[] => {
    const s = st();
    const base = sqlTables(engine === "mysql").filter((t) => !s.dropped[rid]?.includes(t.name));
    const extra = Object.entries(s.created[rid] ?? {}).map(([name, columns]): Table => ({ schema: engine === "mysql" ? "app" : "public", name, kind: "table", rows: 0, columns, row: () => [] }));
    return [...base, ...extra].map((t) => (s.emptied[rid]?.includes(t.name) ? { ...t, rows: 0 } : t));
  };
  const page = (total: number, cursor: string | undefined, limit: number) => {
    const off = Math.max(0, Number(cursor) || 0);
    const n = Math.min(limit, Math.max(0, total - off));
    return { off, n, next: off + n < total ? String(off + n) : undefined };
  };
  const limitOf = (l?: number) => Math.min(l || 500, 500); // db.explorer.max_rows default

  // ---- Redis ----
  const redisDb = (rid: string) => (st().redis[rid] ??= redisSeed());
  const globRe = (p: string) => new RegExp(`^${p.replace(/[.+^${}()|\\]/g, "\\$&").replace(/\*/g, ".*").replace(/\?/g, ".")}$`);
  const sizeOf = (v: RedisValue) => (v.type === "string" ? v.v.length : v.type === "hash" ? Object.keys(v.v).length : v.v.length);

  // ---- Mongo ----
  const mongoDb = (rid: string) => (st().mongo[rid] ??= mongoSeed());
  const docsResult = (docs: Record<string, unknown>[], elapsedMs: number, next?: string): Result => {
    const cols: Column[] = [];
    for (const d of docs) for (const k of Object.keys(d)) if (!cols.some((c) => c.name === k)) cols.push({ name: k });
    return { columns: cols, rows: docs.map((d) => cols.map((c) => d[c.name] ?? null)), next, elapsedMs };
  };

  const ms = () => 1 + Math.floor(Math.random() * 18);

  function view(rid: string): DatabaseView {
    const { envId, r } = find(rid);
    const engine = engineOf(r);
    const head = server.headResource(rid);
    const img = r.source?.image ?? "";
    const v: DatabaseView = {
      engine,
      image: img,
      version: tag(img),
      running: head?.status?.state === "active",
      deploymentId: head?.status?.deploymentId,
      explorer: !!engine,
      extensions: engine === "postgres",
      connect: engine === "postgres" ? ["DATABASE_URL", "DATABASE_UNPOOLED_URL"] : engine === "redis" ? ["REDIS_URL"] : engine === "mongo" ? ["MONGO_URL"] : engine === "mysql" ? ["MYSQL_URL"] : [],
    };
    if (engine === "postgres") v.pooling = pooling(envId, rid);
    return v;
  }

  function pooling(envId: string, rid: string): PoolingView {
    const pid = st().poolers[rid];
    const p = pid ? server.draftResources(envId).find((x) => x.id === pid) : undefined;
    if (!p) return { enabled: false, mode: "transaction", maxClientConn: 200, defaultPoolSize: 20 };
    const vars = Object.fromEntries(server.draftVariables(pid!).map((x) => [x.name, x.value]));
    return { enabled: true, resourceId: pid, name: p.name, mode: (vars.POOL_MODE as PoolingView["mode"]) || "transaction", maxClientConn: Number(vars.MAX_CLIENT_CONN) || 200, defaultPoolSize: Number(vars.DEFAULT_POOL_SIZE) || 20 };
  }

  const stageVar = (envId: string, rid: string, name: string, key: string, before: string | undefined, after: string | undefined) =>
    server.stage(envId, { resourceId: rid, resourceName: name, op: "update", path: `variables.${key}`, before, after, summary: after === undefined ? `Remove ${key} from ${name}` : before === undefined ? `Add ${key} to ${name}` : `Change ${key} on ${name}` });

  const api: DatabaseApi = {
    database: (id) => call(() => view(id)),

    objects: (id) =>
      call((): DbObject[] => {
        const { engine } = open(id);
        if (engine === "redis") return [{ name: "db0", kind: "keyspace", rows: Object.keys(redisDb(id)).length }];
        if (engine === "mongo") return Object.entries(mongoDb(id)).map(([name, docs]) => ({ schema: "app", name, kind: "collection", rows: docs.length }));
        return tables(id, engine).map((t) => ({ schema: t.schema, name: t.name, kind: t.kind, rows: t.rows }));
      }),

    browse: (id, req: BrowseRequest) =>
      call((): Result => {
        const { engine } = open(id);
        const limit = limitOf(req.limit);
        if (engine === "redis") {
          const db = redisDb(id);
          if (req.key) {
            const v = db[req.key];
            if (!v) throw fail(404, "db_not_found", `The key "${req.key}" doesn't exist`, "It may have expired or been deleted since the list was loaded. Refresh the key list.");
            const all: { columns: Column[]; rows: unknown[][] } =
              v.type === "string"
                ? { columns: [{ name: "value" }], rows: [[v.v]] }
                : v.type === "hash"
                  ? { columns: [{ name: "field" }, { name: "value" }], rows: Object.entries(v.v) }
                  : v.type === "list"
                    ? { columns: [{ name: "index" }, { name: "value" }], rows: v.v.map((x, i) => [i, x]) }
                    : v.type === "set"
                      ? { columns: [{ name: "member" }], rows: v.v.map((x) => [x]) }
                      : v.type === "zset"
                        ? { columns: [{ name: "member" }, { name: "score" }], rows: v.v }
                        : { columns: [{ name: "id" }, { name: "fields" }], rows: v.v };
            const p = page(all.rows.length, req.cursor, limit);
            return { columns: all.columns, rows: all.rows.slice(p.off, p.off + p.n), next: p.next, elapsedMs: ms() };
          }
          const re = globRe(req.pattern || "*");
          const keys = Object.keys(db).filter((k) => re.test(k)).sort();
          const p = page(keys.length, req.cursor, limit);
          return {
            columns: [{ name: "key" }, { name: "type" }, { name: "ttl", type: "seconds" }, { name: "size" }],
            rows: keys.slice(p.off, p.off + p.n).map((k) => [k, db[k]!.type, db[k]!.ttl, sizeOf(db[k]!)]),
            next: p.next,
            elapsedMs: ms(),
          };
        }
        if (engine === "mongo") {
          const docs = mongoDb(id)[req.name ?? ""];
          if (!docs) throw fail(404, "db_not_found", `No collection "${req.name}"`, "It may have been dropped. Refresh the list.");
          const p = page(docs.length, req.cursor, limit);
          return docsResult(docs.slice(p.off, p.off + p.n), ms(), p.next);
        }
        const t = tables(id, engine).find((x) => x.name === req.name && (!req.schema || x.schema === req.schema));
        if (!t) throw fail(404, "db_not_found", `No table ${req.schema ? `${req.schema}.` : ""}${req.name}`, "It may have been dropped or renamed. Refresh the object list.");
        const total = t.rows < 0 ? 300 : t.rows;
        const p = page(total, req.cursor, limit);
        return { columns: t.columns, rows: Array.from({ length: p.n }, (_, k) => t.row(p.off + k)), next: p.next, elapsedMs: ms() + Math.floor(p.n / 40) };
      }),

    classify: (id, query) =>
      call(() => {
        const { r } = find(id);
        const engine = engineOf(r);
        if (!engine) throw fail(422, "not_a_database", "Kild can't open this one", `${r.name} isn't a database the explorer knows.`);
        return classifyMock(engine, query);
      }),

    query: (id, input) =>
      call((): QueryOutput => {
        const { r } = find(id);
        const engine = engineOf(r);
        const cls = classifyMock(engine, input.query);
        if (input.write) {
          if (cls.dangerous && input.confirm?.trim() !== r.name)
            throw fail(428, "confirmation_required", "Type the database name to run this", `${cls.reason ?? "This statement is destructive."} Send confirm: "${r.name}" to run it.`);
          if (!input.confirm?.trim()) throw fail(428, "confirmation_required", "Confirm the write", 'A write needs confirming. Send "confirm": "yes".');
        }
        open(id);
        if (cls.write && !input.write) throw fail(403, "db_read_only", "This statement writes", `${cls.reason ?? "It changes data."} Turn on Write mode and confirm to run it.`);
        // shortcut: writes are not recorded in the mock activity feed (MockServer.recordActivity is private); add a public hook if the feed should show them.
        const result = run(id, engine, input.query, !!input.write);
        save();
        return { result, classification: cls };
      }),

    extensions: (id) =>
      call((): Extension[] => {
        const { r, engine } = open(id);
        if (engine !== "postgres") throw fail(422, "extensions_unsupported", "Extensions are a Postgres feature", `${r.name} runs ${engine}.`);
        const on = st().ext[id] ?? {};
        const img = r.source?.image ?? "";
        const base = EXTENSIONS.map((x) => ({ ...x, installedVersion: on[x.name] ?? x.installedVersion, available: true }));
        const variants = VARIANTS.map(({ repo, image, ...x }): Extension => {
          const have = img.startsWith(repo);
          return have ? { ...x, installedVersion: on[x.name], available: true } : { name: x.name, title: x.title, available: false, image: image.replace("${MAJOR}", /\d+/.exec(tag(img))?.[0] ?? "17") };
        });
        return [...base, ...variants];
      }),

    setExtension: (id, name, input) =>
      call(() => {
        if (!input.enabled && input.confirm !== name)
          throw fail(428, "confirmation_required", "Type the extension name to turn it off", `DROP EXTENSION removes ${name}'s types, functions and operators${input.cascade ? " and everything built on them (cascade)" : ""}. Send confirm: "${name}".`);
        const { envId, r, engine } = open(id);
        if (engine !== "postgres") throw fail(422, "extensions_unsupported", "Extensions are a Postgres feature", `${r.name} runs ${engine}.`);
        const img = r.source?.image ?? "";
        const variant = VARIANTS.find((x) => x.name === name);
        if (input.enabled && variant && !img.startsWith(variant.repo)) {
          if (!/^postgres(:|$)/.test(img) && engineOfImage(img) === "postgres" && !img.startsWith(variant.repo))
            throw fail(409, "extension_image_conflict", "That needs a different image", `${r.name} runs ${img}; ${name} is in ${variant.repo}, which lacks what ${img.split(":")[0]} adds. Use an image with both (set it in Settings › Source), or go back to postgres first.`);
          const image = variant.image.replace("${MAJOR}", /\d+/.exec(tag(img))?.[0] ?? "17");
          server.mutateEnv(envId, () => server.stage(envId, { resourceId: id, resourceName: r.name, op: "update", path: "source", before: r.source, after: { ...r.source, image }, summary: `Switch ${r.name} to ${image} (for ${variant.title})` }));
          return { state: "staged" as const, image, changeset: server.finish(envId) ?? undefined };
        }
        if (!EXTENSIONS.some((x) => x.name === name) && !variant) throw fail(422, "db_query_failed", `extension "${name}" is not available`, `${r.name}'s image doesn't ship ${name}. Build an image with it and set it in Settings › Source.`);
        const on = (st().ext[id] ??= {});
        if (input.enabled) on[name] = EXTENSIONS.find((x) => x.name === name)?.defaultVersion ?? variant?.defaultVersion ?? "1.0";
        else {
          if (name === "plpgsql" && !input.cascade) throw fail(422, "db_query_failed", "cannot drop extension plpgsql because other objects depend on it", "Functions in the database are written in PL/pgSQL. Turn on Cascade to drop them too, or leave it on.");
          delete on[name];
        }
        save();
        return { state: input.enabled ? ("enabled" as const) : ("disabled" as const) };
      }),

    setPooling: (id, input) =>
      call(() => {
        const { envId, r } = find(id);
        if (engineOf(r) !== "postgres") throw fail(422, "pooling_unsupported", "Pooling is for Postgres", `${r.name} isn't a Postgres database. PgBouncer pools Postgres connections only.`);
        const s = st();
        let pid = s.poolers[id];
        const draft = server.draftResources(envId);
        if (pid && !draft.some((x) => x.id === pid)) {
          delete s.poolers[id];
          pid = undefined;
        }
        const vars = Object.fromEntries(server.draftVariables(id).map((x) => [x.name, x.value]));
        const direct = vars.DATABASE_UNPOOLED_URL ?? vars.DATABASE_URL ?? "postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:5432/${{ POSTGRES_DB }}";
        server.mutateEnv(envId, () => {
          if (input.enabled && !pid) {
            pid = server.newId("res");
            const name = `${r.name}-pooler`;
            const hostname = name.toLowerCase().replace(/[^a-z0-9-]+/g, "-");
            const pooler: Resource = {
              id: pid,
              environmentId: envId,
              kind: "service",
              name,
              icon: { kind: "lucide", value: "waves" },
              source: { image: "edoburu/pgbouncer:latest" },
              hostname: "",
              internalHost: `${hostname}.internal`,
              position: input.position ?? { x: r.position.x + 320, y: r.position.y },
              references: [],
              volumes: [],
            };
            server.stage(envId, { resourceId: pid, resourceName: name, op: "create", path: "", after: pooler, summary: `Add service “${name}” (PgBouncer for ${r.name})` });
            for (const [k, v] of Object.entries({
              DATABASE_URL: `\${{ ${r.name}.DATABASE_UNPOOLED_URL }}`,
              POOL_MODE: input.mode ?? "transaction",
              MAX_CLIENT_CONN: String(input.maxClientConn || 200),
              DEFAULT_POOL_SIZE: String(input.defaultPoolSize || 20),
              LISTEN_PORT: "6432",
              AUTH_TYPE: "scram-sha-256",
            }))
              stageVar(envId, pid, name, k, undefined, v);
            if (vars.DATABASE_UNPOOLED_URL === undefined) stageVar(envId, id, r.name, "DATABASE_UNPOOLED_URL", undefined, direct);
            stageVar(envId, id, r.name, "DATABASE_URL", vars.DATABASE_URL, `postgresql://\${{ POSTGRES_USER }}:\${{ POSTGRES_PASSWORD }}@\${{ ${name}.KILD_PRIVATE_DOMAIN }}:6432/\${{ POSTGRES_DB }}`);
            s.poolers[id] = pid;
          } else if (input.enabled && pid) {
            const p = draft.find((x) => x.id === pid)!;
            const pv = Object.fromEntries(server.draftVariables(pid).map((x) => [x.name, x.value]));
            if (input.mode) stageVar(envId, pid, p.name, "POOL_MODE", pv.POOL_MODE, input.mode);
            if (input.maxClientConn) stageVar(envId, pid, p.name, "MAX_CLIENT_CONN", pv.MAX_CLIENT_CONN, String(input.maxClientConn));
            if (input.defaultPoolSize) stageVar(envId, pid, p.name, "DEFAULT_POOL_SIZE", pv.DEFAULT_POOL_SIZE, String(input.defaultPoolSize));
          } else if (!input.enabled && pid) {
            const created = server.stagedCreate(envId, pid);
            const cs = server.state.changesets[envId];
            if (created) server.discard(envId, created.id);
            else {
              const head = server.headResource(pid)!;
              if (cs) cs.changes = cs.changes.filter((c) => c.resourceId !== pid);
              server.stage(envId, { resourceId: pid, resourceName: head.name, op: "delete", path: "", before: head, summary: `Delete “${head.name}”` });
            }
            // Point DATABASE_URL back at the database (drop the staged edits if they were never applied).
            const cur = server.state.changesets[envId];
            if (cur && created) cur.changes = cur.changes.filter((c) => !(c.resourceId === id && (c.path === "variables.DATABASE_URL" || c.path === "variables.DATABASE_UNPOOLED_URL")));
            else stageVar(envId, id, r.name, "DATABASE_URL", vars.DATABASE_URL, direct);
            delete s.poolers[id];
          }
          server.finish(envId);
        });
        save();
        return { pooling: pooling(envId, id), changeset: server.finish(envId) ?? undefined };
      }),

    images: (id) => call(() => imagesOf(id)),

    switchImage: (id, input) =>
      call(() => {
        const { envId, r } = find(id);
        const image = input.image.trim();
        if (!validImage(image)) throw fail(422, "invalid", "That isn't an image reference", `image "${image}" is not an image reference: write it as repository:tag, like postgres:17 or ghcr.io/owner/image:tag.`);
        const v = imagesOf(id);
        if (image === v.image) throw fail(409, "image_unchanged", `${r.name} already runs ${image}`, "Pick another image or tag.");
        const other = engineOfImage(image);
        if (other && v.engine && other !== v.engine) throw fail(422, "engine_mismatch", `${repoOf(image)} is another kind of database`, `${image} is a ${other} database; this one is ${v.engine}. An image switch keeps the data files, which another engine can't read. Change the type instead (Settings › Image › Change type).`);
        const risk = riskOf(v, image);
        if (risk !== "none" && input.confirm !== r.name)
          throw fail(428, "confirmation_required", `Back up ${r.name} before this switch`, `${r.name} runs ${v.image}; ${image} may not read its data files. Take a backup first (Backups › Back up now), then switch with freshVolume. To confirm, send confirm: "${r.name}".`);
        server.mutateEnv(envId, () => server.stage(envId, { resourceId: id, resourceName: r.name, op: "update", path: "source", before: r.source, after: { ...r.source, image }, summary: `Switch ${r.name} to ${image}` }));
        save();
        // shortcut: the mock doesn't stage the empty volumes freshVolume makes; it reports the ones the server would detach.
        return { image, risk, detached: input.freshVolume ? v.volumes : [], changeset: server.finish(envId) ?? undefined };
      }),

    replace: (id, input) =>
      call(() => {
        const { envId, r } = find(id);
        const v = imagesOf(id);
        const t = DB_TEMPLATES.find((x) => x.id === input.templateId);
        if (!t) throw fail(404, "not_found", "No such template", `template "${input.templateId}" isn't bundled. GET /v1/resources/{id}/database/images lists the types.`);
        const type = v.types.find((x) => x.templateId === t.id);
        if (!type) throw fail(422, "same_engine", `${t.title} is the same kind of database`, `${r.name} already runs a ${v.engine} database, so switch its image instead: that keeps the data.`);
        if (input.confirm !== r.name) throw fail(428, "confirmation_required", "Type the database's name to change its type", `${r.name} becomes an empty ${t.title} database: its data is not converted. To confirm, send confirm: "${r.name}".`);
        const nid = server.newId("res");
        const name = input.name?.trim() || r.name;
        server.mutateEnv(envId, () => {
          const created = server.stagedCreate(envId, id);
          if (created) server.discard(envId, created.id);
          else server.stage(envId, { resourceId: id, resourceName: r.name, op: "delete", path: "", before: server.headResource(id), summary: `Delete “${r.name}”` });
          const hostname = name.toLowerCase().replace(/[^a-z0-9-]+/g, "-");
          const next: Resource = { ...r, id: nid, name, icon: type.icon as Resource["icon"], source: { image: t.image }, hostname: "", internalHost: `${hostname}.internal`, references: [], volumes: [], status: undefined };
          server.stage(envId, { resourceId: nid, resourceName: name, op: "create", path: "", after: next, summary: `Add database “${name}” (${t.title}, in place of ${r.name})` });
          server.finish(envId);
        });
        save();
        return { resourceId: nid, ids: { [t.id]: nid }, detached: v.volumes, breaks: type.breaks, notes: [], changeset: server.finish(envId) ?? undefined };
      }),
  };

  function imagesOf(id: string): DatabaseImages {
    const { envId, r } = find(id);
    const others = server.draftResources(envId).filter((x) => x.id !== id).map((x) => ({ id: x.id, name: x.name, vars: server.draftVariables(x.id) }));
    return mockImages(r, others);
  }

  // ---------------------------------------------------------------- statements

  function run(rid: string, engine: Engine, text: string, write: boolean): Result {
    const t0 = ms();
    if (engine === "redis") return runRedis(rid, text, t0);
    if (engine === "mongo") return runMongo(rid, text, t0);
    const stmts = sqlStatements(text);
    if (stmts.length > 1) throw fail(422, "db_multiple_statements", "Only one statement can run at a time", "The text holds more than one statement. Run the statements one by one, or select only the statement you want to run.");
    const up = stmts[0] ?? "";
    const kw = /^[A-Z]+/.exec(up)?.[0] ?? "";
    const list = tables(rid, engine);
    const tableIn = (re: RegExp) => {
      const m = re.exec(text);
      const raw = m?.[1]?.replace(/[`"]/g, "") ?? "";
      const name = raw.split(".").pop()!;
      return { raw, t: list.find((x) => x.name.toLowerCase() === name.toLowerCase()) };
    };
    const missing = (raw: string) =>
      fail(422, "db_query_failed", engine === "mysql" ? `Table 'app.${raw}' doesn't exist` : `relation "${raw}" does not exist`, "The query names a table that isn't there. Check the name in the Browse list (quoted names are case-sensitive).");
    if (kw === "SELECT" || kw === "TABLE" || kw === "WITH") {
      const from = tableIn(/\bfrom\s+([\w."`]+)/i);
      if (!from.raw) {
        if (/version\(\)/i.test(text)) return { columns: [{ name: "version", type: "text" }], rows: [[engine === "mysql" ? "8.4.3" : "PostgreSQL 17.2 on x86_64-pc-linux-musl"]], command: "SELECT 1", elapsedMs: t0 };
        if (/now\(\)|current_timestamp/i.test(text)) return { columns: [{ name: "now", type: "timestamptz" }], rows: [[new Date().toISOString()]], command: "SELECT 1", elapsedMs: t0 };
        const m = /select\s+(.+?)\s*;?\s*$/is.exec(text);
        return { columns: [{ name: "?column?" }], rows: [[m && /^-?\d+(\.\d+)?$/.test(m[1]!.trim()) ? Number(m[1]) : (m?.[1] ?? null)]], command: "SELECT 1", elapsedMs: t0 };
      }
      if (!from.t) throw missing(from.raw);
      const total = from.t.rows < 0 ? 300 : from.t.rows;
      if (/count\s*\(\s*\*\s*\)/i.test(text)) return { columns: [{ name: "count", type: "int8" }], rows: [[total]], command: "SELECT 1", elapsedMs: t0 };
      const lim = Math.min(Number(/\blimit\s+(\d+)/i.exec(text)?.[1] ?? 500), 500, total);
      return { columns: from.t.columns, rows: Array.from({ length: lim }, (_, i) => from.t!.row(i)), command: `SELECT ${lim}`, truncated: lim === 500 && total > 500, elapsedMs: t0 + Math.floor(lim / 30) };
    }
    if (["SHOW", "EXPLAIN", "DESCRIBE", "DESC", "VALUES"].includes(kw)) return { columns: [{ name: "QUERY PLAN" }], rows: [["Seq Scan on users  (cost=0.00..24.40 rows=1240 width=72)"]], command: kw, elapsedMs: t0 };
    if (!write) throw fail(422, "db_syntax", `syntax error at or near "${text.trim().split(/\s+/)[0]}"`, "The database couldn't parse the statement. Check the spelling of keywords and that quotes and parentheses are balanced.");
    const s = st();
    if (kw === "DROP") {
      const d = tableIn(/\bdrop\s+table\s+(?:if\s+exists\s+)?([\w."`]+)/i);
      if (!d.t) throw missing(d.raw);
      (s.dropped[rid] ??= []).push(d.t.name);
      if (s.created[rid]) delete s.created[rid][d.t.name];
      return { columns: [], rows: [], command: "DROP TABLE", elapsedMs: t0 };
    }
    if (kw === "TRUNCATE" || (kw === "DELETE" && !/\bwhere\b/i.test(text))) {
      const d = tableIn(kw === "TRUNCATE" ? /\btruncate\s+(?:table\s+)?([\w."`]+)/i : /\bfrom\s+([\w."`]+)/i);
      if (!d.t) throw missing(d.raw);
      (s.emptied[rid] ??= []).push(d.t.name);
      return { columns: [], rows: [], command: kw === "TRUNCATE" ? "TRUNCATE TABLE" : `DELETE ${d.t.rows}`, affected: kw === "TRUNCATE" ? undefined : Math.max(0, d.t.rows), elapsedMs: t0 };
    }
    if (kw === "CREATE") {
      const m = /create\s+table\s+(?:if\s+not\s+exists\s+)?([\w"`]+)\s*\(([\s\S]*)\)/i.exec(text);
      if (m) {
        const cols = m[2]!.split(",").map((c) => c.trim().split(/\s+/)).filter((p) => p[0] && !/^(primary|unique|constraint|foreign|check)$/i.test(p[0])).map((p) => ({ name: p[0]!.replace(/[`"]/g, ""), type: (p[1] ?? "text").toLowerCase() }));
        (s.created[rid] ??= {})[m[1]!.replace(/[`"]/g, "")] = cols;
      }
      return { columns: [], rows: [], command: "CREATE TABLE", elapsedMs: t0 };
    }
    const affected = kw === "INSERT" ? Math.max(1, (text.match(/\)\s*,\s*\(/g)?.length ?? 0) + 1) : 1 + Math.floor(Math.random() * 3);
    return { columns: [], rows: [], command: kw === "INSERT" ? `INSERT 0 ${affected}` : `${kw} ${affected}`, affected, elapsedMs: t0 };
  }

  function runRedis(rid: string, text: string, t0: number): Result {
    const args = redisArgs(text.trim());
    if (!args?.length) throw fail(422, "db_syntax", "Can't read this command", "A quote is not closed. Close it, or escape it with a backslash.");
    const db = redisDb(rid);
    const [cmd, key = "", ...rest] = args;
    const name = cmd!.toUpperCase();
    const v = db[key];
    const one = (x: unknown): Result => ({ columns: [{ name: "value" }], rows: [[x]], command: name, elapsedMs: t0 });
    const wrongType = () => fail(422, "db_query_failed", "WRONGTYPE Operation against a key holding the wrong kind of value", `${key} is a ${v?.type}. Use the matching command (TYPE ${key} tells which).`);
    switch (name) {
      case "PING":
        return one("PONG");
      case "DBSIZE":
        return one(Object.keys(db).length);
      case "TYPE":
        return one(v?.type ?? "none");
      case "TTL":
        return one(v ? v.ttl : -2);
      case "GET":
        if (v && v.type !== "string") throw wrongType();
        return one(v?.v ?? null);
      case "HGETALL":
        if (v && v.type !== "hash") throw wrongType();
        return { columns: [{ name: "field" }, { name: "value" }], rows: v ? Object.entries(v.v) : [], command: name, elapsedMs: t0 };
      case "LRANGE":
        if (v && v.type !== "list") throw wrongType();
        return { columns: [{ name: "index" }, { name: "value" }], rows: v?.type === "list" ? v.v.slice(Number(rest[0] ?? 0), Number(rest[1] ?? -1) + 1 || undefined).map((x, i) => [i, x]) : [], command: name, elapsedMs: t0 };
      case "SMEMBERS":
        if (v && v.type !== "set") throw wrongType();
        return { columns: [{ name: "member" }], rows: v?.type === "set" ? v.v.map((x) => [x]) : [], command: name, elapsedMs: t0 };
      case "ZRANGE":
        if (v && v.type !== "zset") throw wrongType();
        return { columns: [{ name: "member" }, { name: "score" }], rows: v?.type === "zset" ? v.v : [], command: name, elapsedMs: t0 };
      case "XRANGE":
        if (v && v.type !== "stream") throw wrongType();
        return { columns: [{ name: "id" }, { name: "fields" }], rows: v?.type === "stream" ? v.v : [], command: name, elapsedMs: t0 };
      case "KEYS":
      case "SCAN": {
        const pat = name === "KEYS" ? key : (rest[rest.findIndex((x) => x.toUpperCase() === "MATCH") + 1] ?? "*");
        const re = globRe(pat || "*");
        return { columns: [{ name: "key" }], rows: Object.keys(db).filter((k) => re.test(k)).sort().slice(0, 500).map((k) => [k]), command: name, elapsedMs: t0 };
      }
      case "INFO":
        return one("# Server\nredis_version:7.4.1\nredis_mode:standalone\nuptime_in_days:6\n# Keyspace\ndb0:keys=" + Object.keys(db).length);
      case "SET":
        db[key] = { type: "string", v: rest[0] ?? "", ttl: -1 };
        return one("OK");
      case "INCR": {
        const n = Number(v?.type === "string" ? v.v : 0) + 1;
        db[key] = { type: "string", v: String(n), ttl: v?.ttl ?? -1 };
        return one(n);
      }
      case "DEL":
      case "UNLINK": {
        const n = [key, ...rest].filter((k) => k in db).length;
        for (const k of [key, ...rest]) delete db[k];
        return { ...one(n), affected: n };
      }
      case "EXPIRE":
        if (v) v.ttl = Number(rest[0]);
        return one(v ? 1 : 0);
      case "HSET":
        if (v && v.type !== "hash") throw wrongType();
        db[key] = { type: "hash", ttl: v?.ttl ?? -1, v: { ...(v?.type === "hash" ? v.v : {}), ...Object.fromEntries(rest.flatMap((x, i) => (i % 2 ? [] : [[x, rest[i + 1] ?? ""]]))) } };
        return one(Math.floor(rest.length / 2));
      case "LPUSH":
      case "RPUSH":
        if (v && v.type !== "list") throw wrongType();
        db[key] = { type: "list", ttl: v?.ttl ?? -1, v: name === "LPUSH" ? [...rest.reverse(), ...(v?.type === "list" ? v.v : [])] : [...(v?.type === "list" ? v.v : []), ...rest] };
        return one((db[key]!.v as string[]).length);
      case "SADD":
        if (v && v.type !== "set") throw wrongType();
        db[key] = { type: "set", ttl: v?.ttl ?? -1, v: [...new Set([...(v?.type === "set" ? v.v : []), ...rest])] };
        return one(rest.length);
      case "FLUSHDB":
      case "FLUSHALL":
        for (const k of Object.keys(db)) delete db[k];
        return one("OK");
    }
    throw fail(422, "db_query_failed", `ERR unknown command '${cmd}'`, "The mock knows the common commands (GET, SET, HGETALL, LRANGE, SMEMBERS, ZRANGE, XRANGE, SCAN, DEL, EXPIRE, INCR, FLUSHDB…). The real explorer runs any command Redis does.");
  }

  function runMongo(rid: string, text: string, t0: number): Result {
    let d: Record<string, unknown>;
    try {
      d = JSON.parse(text) as Record<string, unknown>;
    } catch (err) {
      throw fail(422, "db_syntax", "This isn't a JSON command document", `${err instanceof Error ? err.message : "It doesn't parse"}. Write one document like {"find": "users", "filter": {}, "limit": 20}.`);
    }
    const name = Object.keys(d).find((k) => k !== "$db") ?? "";
    const coll = String(d[name]);
    const db = mongoDb(rid);
    const docs = db[coll];
    const match = (doc: Record<string, unknown>, f: unknown) => !f || typeof f !== "object" || Object.entries(f as object).every(([k, val]) => JSON.stringify(k.split(".").reduce<unknown>((o, p) => (o as Record<string, unknown> | undefined)?.[p], doc)) === JSON.stringify(val));
    switch (name.toLowerCase()) {
      case "ping":
        return docsResult([{ ok: 1 }], t0);
      case "listcollections":
        return docsResult(Object.keys(db).map((n) => ({ name: n, type: "collection" })), t0);
      case "find": {
        const got = (docs ?? []).filter((x) => match(x, d.filter)).slice(0, Math.min(Number(d.limit) || 500, 500));
        return { ...docsResult(got, t0), command: "find" };
      }
      case "count":
      case "countdocuments":
        return { ...docsResult([{ n: (docs ?? []).filter((x) => match(x, d.query ?? d.filter)).length, ok: 1 }], t0), command: name };
      case "aggregate":
        return { ...docsResult((docs ?? []).slice(0, 20), t0), command: "aggregate" };
      case "insert": {
        const ins = (d.documents as Record<string, unknown>[] | undefined) ?? [];
        (db[coll] ??= []).push(...ins.map((x, i) => ({ _id: `new${Date.now().toString(16)}${i}`, ...x })));
        return { ...docsResult([{ n: ins.length, ok: 1 }], t0), affected: ins.length, command: "insert" };
      }
      case "delete": {
        const before = docs?.length ?? 0;
        const q = (d.deletes as { q?: unknown }[] | undefined)?.[0]?.q;
        if (docs) db[coll] = docs.filter((x) => (q && Object.keys(q).length ? !match(x, q) : false));
        const n = before - (db[coll]?.length ?? 0);
        return { ...docsResult([{ n, ok: 1 }], t0), affected: n, command: "delete" };
      }
      case "update":
        return { ...docsResult([{ n: 1, nModified: 1, ok: 1 }], t0), affected: 1, command: "update" };
      case "drop":
        if (!docs) throw fail(404, "db_query_failed", "ns not found", `There's no collection "${coll}". Check the name in the Browse list.`);
        delete db[coll];
        return { ...docsResult([{ ok: 1 }], t0), command: "drop" };
    }
    throw fail(422, "db_query_failed", `no such command: '${name}'`, "The mock knows find, count, aggregate, insert, delete, update, drop, listCollections and ping. The real explorer runs any command MongoDB does.");
  }

  return api;
}

/** For tests. */
export function resetMockDatabase() {
  instance = null;
}
