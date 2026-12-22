// GET /v1/functions/{id}/connections of the mock, like core/api/ops_function_access.go:
// what the function's applied variables refer to, so connecting something on
// the canvas and applying it shows it here. A Postgres or MySQL is "SQL is off",
// any other database or service is reached by its variables, and only f/wasm
// gives tokens.
import type { Resource } from "@/api/types";
import { variableRefKeys } from "@/mock/catalog";
import type { MockState } from "@/mock/data";
import type { FunctionConnectionsView, FunctionConnectionView, FunctionRunnerView, FunctionView } from "./api";

const API = "http://kild.internal";
const LANGUAGES = [
  { id: "rust", label: "Rust" },
  { id: "go", label: "Go" },
  { id: "javascript", label: "JavaScript" },
  { id: "python", label: "Python" },
];

interface Call {
  action: string;
  label: string;
  method: string;
  path: string;
  body?: string;
}
const CALLS: Record<string, Call[]> = {
  kv: [
    { action: "read", label: "Read a key", method: "GET", path: "/keys/greeting" },
    { action: "write", label: "Write a key", method: "PUT", path: "/keys/greeting?ttl=3600", body: "hello" },
    { action: "list", label: "List keys", method: "GET", path: "/keys?prefix=user/" },
  ],
  queues: [{ action: "publish", label: "Send a message", method: "POST", path: "/messages", body: `{"order": 42}` }],
  buckets: [
    { action: "read", label: "Read an object", method: "GET", path: "/objects/notes/hello.txt" },
    { action: "write", label: "Write an object", method: "PUT", path: "/objects/notes/hello.txt", body: "hello" },
    { action: "list", label: "List objects", method: "GET", path: "/objects?prefix=notes/" },
  ],
  sql: [{ action: "query", label: "Run a query", method: "POST", path: "", body: `{"query": "select now()"}` }],
};

/** Enough to see the panel with: the server writes a whole function (core/functions/starters). */
const code = (language: string, c: Call) => `${language === "python" ? "#" : "//"} ${c.label}.
${c.method} KILD_API + "${c.path}"
authorization: Bearer KILD_TOKEN
${c.body ?? ""}`;

/** The path on the data API ("" when it does not lead there) and the function's rights. */
function reach(r: Resource, engine: string | undefined): { path: string; access: FunctionConnectionView["access"] } {
  if (r.kind === "kv") return { path: "kv", access: ["read", "write"] };
  if (r.kind === "queue") return { path: "queues", access: ["publish", "consume"] };
  if (r.kind === "bucket") return { path: "buckets", access: ["read", "write"] };
  if (engine === "postgres" || engine === "mysql") return { path: "sql", access: ["read", "write"] };
  return { path: "", access: [] };
}

function connection(r: Resource, variables: string[]): FunctionConnectionView {
  const engine = r.kind === "database" ? /postgres|mysql|mariadb|redis|mongo/i.exec(r.source?.image ?? "")?.[0].toLowerCase().replace("mariadb", "mysql") : undefined;
  const { path, access } = reach(r, engine);
  const base = { id: r.id, name: r.name, kind: r.kind === "database" ? "service" : r.kind, engine, access, variables };
  if (!path)
    return {
      ...base,
      state: "unreachable",
      reason: "The data API leads to key-value stores, queues, buckets, Postgres, MySQL and MariaDB. Use the address in the variable for this one, if the function's runner can reach it.",
      snippets: [],
    };
  const at = `/v1/data/${path}/${encodeURIComponent(r.name)}`;
  return {
    ...base,
    url: API + at,
    state: path === "sql" ? "sql_off" : "ready",
    reason: path === "sql" ? "SQL over HTTP is off on this server, because it lets functions run statements in databases. An admin can turn it on: dataapi.sql.enabled." : undefined,
    snippets: LANGUAGES.flatMap((l) => CALLS[path]!.map((c) => ({ action: c.action, label: c.label, language: l.id, code: code(l.id, { ...c, path: at + c.path }) }))),
  };
}

export function mockConnections(state: Pick<MockState, "resources" | "variables"> | undefined, fn: FunctionView, runner: FunctionRunnerView): FunctionConnectionsView {
  const all = state?.resources[fn.environmentId] ?? [];
  const names = new Map<string, string[]>();
  for (const e of variableRefKeys(all, (rid) => state?.variables[rid] ?? [])) if (e.from === fn.id) names.set(e.to, [...(names.get(e.to) ?? []), e.key]);
  const token = !runner.artifacts
    ? { state: "unsupported" as const, reason: `${runner.component} does not hand out function tokens yet. Use the function's variables: they carry each resource's address and token.` }
    : !fn.serving
      ? { state: "not_deployed" as const, reason: "The function gets its token when it is deployed." }
      : { state: "ready" as const };
  return {
    api: API,
    token: { ...token, ttlMs: 900_000, recheckMs: 10_000 },
    languages: LANGUAGES,
    connections: all
      .filter((r) => names.has(r.id))
      .map((r) => connection(r, names.get(r.id)!))
      .sort((a, b) => a.name.localeCompare(b.name)),
  };
}
