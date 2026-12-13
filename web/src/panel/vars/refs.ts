// Variable references (docs/11-platform-core.md "Variables"): parsing
// `${{ service.VAR }}` / `${{ shared.KEY }}` / `${{ VAR }}` / `${{ fn(args) }}`,
// resolving them against the environment's catalog, previews and cycle
// detection. Same rules as the server (core/api/varrefs.go), which stays
// authoritative on save:
// - `shared.KEY` → a shared variable; `ns.KEY` → the resource named ns (any case) or with hostname ns;
//   a bare `KEY` → this resource;
// - inside a resource: its variables, then its exports, then Kild's values (RAILWAY_X means KILD_X);
// - graph nodes are "<resourceId>/<KEY>" and "shared/<KEY>"; sealed values and platform values are leaves.
import type { CatalogKey, CatalogResource, ID, VariableCatalog } from "@/api/types";

export type Token =
  | { kind: "text"; start: number; end: number; text: string }
  | { kind: "ref"; start: number; end: number; raw: string; ns?: string; key: string }
  | { kind: "fn"; start: number; end: number; raw: string; name: string; args: string[] };

const REF = /\$\{\{([\s\S]*?)\}\}/g;
const FN = /^([A-Za-z_]\w*)\s*\(([\s\S]*)\)$/;

/** Splits a value into literal text, references and function calls. An unclosed `${{` stays text. */
export function tokenize(value: string): Token[] {
  const out: Token[] = [];
  let last = 0;
  for (const m of value.matchAll(REF)) {
    const start = m.index;
    const end = start + m[0].length;
    if (start > last) out.push({ kind: "text", start: last, end: start, text: value.slice(last, start) });
    const inner = m[1]!.trim();
    const fn = FN.exec(inner);
    if (fn) {
      const args = fn[2]!.trim() ? fn[2]!.split(",").map((a) => a.trim()) : [];
      out.push({ kind: "fn", start, end, raw: m[0], name: fn[1]!, args });
    } else {
      const dot = inner.indexOf(".");
      out.push(dot < 0 ? { kind: "ref", start, end, raw: m[0], key: inner } : { kind: "ref", start, end, raw: m[0], ns: inner.slice(0, dot).trim(), key: inner.slice(dot + 1).trim() });
    }
    last = end;
  }
  if (last < value.length) out.push({ kind: "text", start: last, end: value.length, text: value.slice(last) });
  return out;
}

export const hasRefs = (value: string | undefined) => !!value && value.includes("${{");

// ---- index ----

export interface CatalogIndex {
  catalog: VariableCatalog;
  byId: Map<ID, CatalogResource>;
  keys: Map<ID, Map<string, CatalogKey>>;
  shared: Map<string, CatalogKey>;
  ns: Map<string, CatalogResource>;
}

const cache = new WeakMap<VariableCatalog, CatalogIndex>();

export function indexCatalog(catalog: VariableCatalog): CatalogIndex {
  let idx = cache.get(catalog);
  if (idx) return idx;
  const byId = new Map<ID, CatalogResource>();
  const keys = new Map<ID, Map<string, CatalogKey>>();
  const ns = new Map<string, CatalogResource>();
  for (const r of catalog.resources) {
    byId.set(r.id, r);
    const m = new Map<string, CatalogKey>();
    for (const k of r.keys) if (!m.has(k.name)) m.set(k.name, k); // user wins over export over platform (server order)
    keys.set(r.id, m);
    if (r.hostname) ns.set(r.hostname.toLowerCase(), r);
  }
  for (const r of catalog.resources) ns.set(r.name.toLowerCase(), r); // names win over hostnames
  idx = { catalog, byId, keys, shared: new Map(catalog.shared.map((k) => [k.name, k])), ns };
  cache.set(catalog, idx);
  return idx;
}

/**
 * The catalog with this resource's own variables replaced by `vars` (the
 * editor's rows: name → value, undefined when sealed). Local edits count for
 * previews and cycles before they are staged.
 */
export function withOwnVars(catalog: VariableCatalog, selfId: ID, vars: Record<string, string | undefined>): VariableCatalog {
  return {
    ...catalog,
    resources: catalog.resources.map((r) => {
      if (r.id !== selfId) return r;
      const user: CatalogKey[] = Object.entries(vars)
        .sort(([a], [b]) => a.localeCompare(b))
        .map(([name, value]) => ({ name, kind: "user", value, sealed: value === undefined }));
      const names = new Set(Object.keys(vars));
      return { ...r, keys: [...user, ...r.keys.filter((k) => k.kind !== "user" && !names.has(k.name))] };
    }),
  };
}

// ---- resolution ----

export type Target =
  | { ok: true; node: string; label: string; key: CatalogKey; resource?: CatalogResource; shared?: boolean }
  | { ok: false; problem: string };

function keyIn(idx: CatalogIndex, id: ID, key: string): CatalogKey | undefined {
  const m = idx.keys.get(id);
  return m?.get(key) ?? (key.startsWith("RAILWAY_") ? m?.get(`KILD_${key.slice(8)}`) : undefined);
}

export function resourceForNs(idx: CatalogIndex, ns: string): CatalogResource | undefined {
  return idx.ns.get(ns.toLowerCase());
}

/** What a reference token points at, seen from resource `selfId`. */
export function resolveRef(idx: CatalogIndex, selfId: ID, tok: { ns?: string; key: string }): Target {
  if (!tok.key) return { ok: false, problem: "Empty reference" };
  if (tok.ns !== undefined && tok.ns.toLowerCase() === "shared") {
    const key = idx.shared.get(tok.key);
    return key ? { ok: true, node: `shared/${key.name}`, label: `shared.${key.name}`, key, shared: true } : { ok: false, problem: `No shared variable named ${tok.key}` };
  }
  const res = tok.ns === undefined ? idx.byId.get(selfId) : resourceForNs(idx, tok.ns);
  if (!res) return { ok: false, problem: tok.ns === undefined ? "This service isn't in the catalog yet" : `No service named “${tok.ns}” in this environment` };
  const key = keyIn(idx, res.id, tok.key);
  if (!key) return { ok: false, problem: res.id === selfId && tok.ns === undefined ? `This service has no variable ${tok.key}` : `${res.name} has no variable ${tok.key}` };
  return { ok: true, node: `${res.id}/${key.name}`, label: res.id === selfId && tok.ns === undefined ? key.name : `${res.name}.${key.name}`, key, resource: res };
}

function nodeKey(idx: CatalogIndex, node: string): { key?: CatalogKey; owner: ID | null } {
  const slash = node.indexOf("/");
  const owner = node.slice(0, slash);
  const name = node.slice(slash + 1);
  if (owner === "shared") return { key: idx.shared.get(name), owner: null };
  return { key: idx.keys.get(owner)?.get(name), owner };
}

function nodeLabel(idx: CatalogIndex, node: string): string {
  const slash = node.indexOf("/");
  const owner = node.slice(0, slash);
  return owner === "shared" ? `shared.${node.slice(slash + 1)}` : `${idx.byId.get(owner)?.name ?? owner}.${node.slice(slash + 1)}`;
}

/** Nodes a node's value points at (unknown references are skipped). */
function edges(idx: CatalogIndex, node: string): string[] {
  const { key, owner } = nodeKey(idx, node);
  if (!key || key.sealed || key.kind === "platform" || !key.value || !hasRefs(key.value)) return [];
  const out: string[] = [];
  for (const t of tokenize(key.value)) {
    if (t.kind !== "ref") continue;
    // A bare KEY inside a shared value has no "self": skip it, like the server.
    if (owner === null && t.ns === undefined) continue;
    const target = resolveRef(idx, owner ?? "", t);
    if (target.ok) out.push(target.node);
  }
  return out;
}

/** Nodes from `from` to `to` (both included) along references, or null when `to` isn't reachable. */
function pathTo(idx: CatalogIndex, from: string, to: string): string[] | null {
  const path: string[] = [];
  const seen = new Set<string>();
  const walk = (n: string): boolean => {
    if (seen.has(n)) return false;
    seen.add(n);
    path.push(n);
    if (n === to) return true;
    for (const e of edges(idx, n)) if (walk(e)) return true;
    path.pop();
    return false;
  };
  return walk(from) ? path : null;
}

/** The first cycle through `start`, as labels ending where it began, or null. */
export function findCycle(idx: CatalogIndex, start: string): string[] | null {
  for (const e of edges(idx, start)) {
    const p = pathTo(idx, e, start);
    if (p) return [start, ...p].map((n) => nodeLabel(idx, n));
  }
  return null;
}

export const SEALED_MASK = "••••••";

/** A node's value with its references filled in, sealed parts masked, nesting cut at `depth`. */
export function resolveNode(idx: CatalogIndex, node: string, depth = 8, seen: string[] = []): string {
  const { key, owner } = nodeKey(idx, node);
  if (!key) return "";
  if (key.sealed) return SEALED_MASK;
  const v = key.value ?? "";
  if (!hasRefs(v) || key.kind === "platform") return v;
  if (depth <= 0 || seen.includes(node)) return "…";
  return tokenize(v)
    .map((t) => {
      if (t.kind === "text") return t.text;
      if (t.kind === "fn") return `‹${t.name}›`;
      if (owner === null && t.ns === undefined) return t.raw;
      const target = resolveRef(idx, owner ?? "", t);
      return target.ok ? resolveNode(idx, target.node, depth - 1, [...seen, node]) : t.raw;
    })
    .join("");
}

export interface Analyzed {
  token: Token;
  target?: Extract<Target, { ok: true }>;
  /** Unknown reference, unknown function or cycle. */
  problem?: string;
  preview?: string;
}

/**
 * Every token of `value` with what it points at, its preview and any problem.
 * `selfKey` is the variable being edited: references leading back to it are cycles.
 */
export function analyze(idx: CatalogIndex, selfId: ID, value: string, selfKey?: string, depth = 8): Analyzed[] {
  // Count the edited value itself, so a cycle shows while typing.
  let index = idx;
  if (selfKey) {
    const self = idx.byId.get(selfId);
    if (self) {
      const keys = self.keys.filter((k) => !(k.name === selfKey && k.kind === "user"));
      index = indexCatalog({
        ...idx.catalog,
        resources: idx.catalog.resources.map((r) => (r.id === selfId ? { ...r, keys: [{ name: selfKey, kind: "user", value, sealed: false }, ...keys] } : r)),
      });
    }
  }
  const fns = new Set(idx.catalog.functions.map((f) => f.name));
  const selfNode = selfKey ? `${selfId}/${selfKey}` : null;
  return tokenize(value).map((token) => {
    if (token.kind === "text") return { token };
    if (token.kind === "fn") {
      const f = idx.catalog.functions.find((x) => x.name === token.name);
      return fns.has(token.name)
        ? { token, preview: `${f?.description ?? "Generated"}` }
        : { token, problem: `Unknown function ${token.name}(). Use ${[...fns].map((n) => `${n}()`).join(" or ")}` };
    }
    const target = resolveRef(index, selfId, token);
    if (!target.ok) return { token, problem: target.problem };
    const loop = selfNode ? pathTo(index, target.node, selfNode) : null;
    if (loop) return { token, target, problem: `Cycle: ${[selfNode!, ...loop].map((n) => nodeLabel(index, n)).join(" → ")}` };
    return { token, target, preview: resolveNode(index, target.node, depth) };
  });
}

/** Problems in a value, one line each (deduplicated). */
export function problemsOf(items: Analyzed[]): string[] {
  return [...new Set(items.flatMap((a) => (a.problem ? [a.problem] : [])))];
}

/** Other resources the given values reference (the wires they create, D42). */
export function referencedIds(idx: CatalogIndex, selfId: ID, values: Iterable<string | undefined>): Set<ID> {
  const out = new Set<ID>();
  for (const v of values) {
    if (!hasRefs(v)) continue;
    for (const t of tokenize(v!)) {
      if (t.kind !== "ref" || t.ns === undefined || t.ns.toLowerCase() === "shared") continue;
      const r = resourceForNs(idx, t.ns);
      if (r && r.id !== selfId) out.add(r.id);
    }
  }
  return out;
}
