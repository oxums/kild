// The in-browser key-value backend (?mock=1), faithful to the dashboard API in
// core/api/ops_kv.go and web/src/kv/types.ts. A kv resource gets its keys
// once it is deployed (in the head, like core/kvs reconcile); a staged one
// answers 404 like the server. Keys live in memory: a reload starts from a
// fresh seed. Every ui.mock.kv_interval each known store gets a few writes
// (a counter, new sessions), the sweeper drops expired keys, and a kv.stats
// event goes out on env.<id> when the version moved.
//
// Try the failure paths: a store whose name contains "broken" reports a store
// problem; one whose name contains "redis" behaves like kv/redis (no ordered
// list, no watch, repeats a key across pages); a stale ifVersion answers 412.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import type { KVApi } from "@/kv/api";
import { fromBase64, isJsonType, isTextType, keyError, namespaceError, toBase64 } from "@/kv/logic";
import type { KVKey, KVValue, KVView } from "@/kv/types";
import { jsonBytes } from "@/live/frames";
import { getSetting } from "@/settings/store";
import { mockServer } from "./index";
import type { MockServer } from "./server";

interface Entry {
  raw: Uint8Array;
  ct: string;
  version: number;
  /** Unix ms; 0: never. */
  expiresAt: number;
}
interface Store {
  version: number;
  /** ns → key → entry. */
  spaces: Map<string, Map<string, Entry>>;
  generation: number;
  published: number;
}

const MiB = 1 << 20;
const GRACE = 7 * 24 * 3_600_000;
const PREVIEW = 200;
const enc = new TextEncoder();
const dec = new TextDecoder();
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const rnd = (n: number) => Array.from({ length: n }, () => "abcdefghijklmnopqrstuvwxyz0123456789"[Math.floor(Math.random() * 36)]).join("");
const fail = (status: number, what: string, why: string, fix: string, code?: string, extra?: Record<string, unknown>) => {
  const e = new ApiError(status, what, `${why} ${fix}`, code);
  e.problem = { status, code, title: what, detail: `${why} ${fix}`, ...extra };
  return e;
};
const iso = (ms: number) => (ms ? new Date(ms).toISOString() : undefined);

let instance: KVApi | null = null;

/** The mock KVApi over the running MockServer. */
export function mockKV(): KVApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockKV(server));
}

export function createMockKV(server: MockServer, now: () => number = Date.now): KVApi {
  const stores = new Map<string, Store>();
  let timer: ReturnType<typeof setTimeout> | null = null;

  const res = (id: string): Resource => {
    const r = server.headResource(id);
    if (!r) {
      const staged = server.state.environments.some((e) => server.draftResources(e.id).some((x) => x.id === id));
      throw staged
        ? fail(404, "No such key-value store", "It is staged but not deployed, so its store does not exist yet.", "Deploy it first (Review in the canvas bar).", "not_found")
        : fail(404, "No such key-value store", `There is no key-value store ${id} in this Kild.`, "Pick one on the canvas.", "not_found");
    }
    if (r.kind !== "kv") throw fail(404, "Not a key-value store", `${r.name} is a ${r.kind}.`, "Key-value operations take a kv resource's id.", "not_a_kv");
    return r;
  };
  const cfg = (r: Resource) => (r.config ?? {}) as { valueMaxBytes?: number; defaultTtl?: number };
  const redis = (r: Resource) => /redis/i.test(r.name);
  const live = (e: Entry, t = now()) => !e.expiresAt || e.expiresAt > t;

  const put = (s: Store, ns: string, key: string, raw: Uint8Array, ct: string, expiresAt: number) => {
    let space = s.spaces.get(ns);
    if (!space) s.spaces.set(ns, (space = new Map()));
    const e: Entry = { raw, ct, version: ++s.version, expiresAt };
    space.set(key, e);
    return e;
  };

  const get = (r: Resource): Store => {
    let s = stores.get(r.id);
    if (s) return s;
    const t = now();
    s = { version: 0, spaces: new Map(), generation: 0, published: 0 };
    if (/empty/i.test(r.name)) return stores.set(r.id, s), s; // the state right after a deploy
    const json = (v: unknown) => enc.encode(JSON.stringify(v));
    const plans = ["free", "pro", "team"];
    for (let i = 1; i <= 140; i++) put(s, "", `user/${i}`, json({ id: i, name: `User ${i}`, email: `user${i}@example.com`, plan: plans[i % 3], seats: (i % 5) + 1, flags: { beta: i % 4 === 0 } }), "application/json", 0);
    for (let i = 1; i <= 24; i++) put(s, "", `session/${rnd(12)}`, enc.encode(`uid=${i}; ua=Mozilla/5.0; ip=10.0.${i}.7`), "text/plain; charset=utf-8", t + (20 + i * 37) * 1000);
    put(s, "", "config/flags", json({ newCheckout: true, darkMode: "auto", rollout: { search: 0.25, ai: 0.05 } }), "application/json", 0);
    put(s, "", "config/banner", enc.encode("Scheduled maintenance on Sunday, 02:00 to 03:00 UTC."), "text/plain; charset=utf-8", t + 6 * 3_600_000);
    put(s, "", "counter/visits", enc.encode("48213"), "text/plain", 0);
    put(s, "", "blob/avatar-7.png", Uint8Array.from({ length: 2400 }, (_, k) => (k < 8 ? [137, 80, 78, 71, 13, 10, 26, 10][k]! : (k * 31 + 7) % 256)), "image/png", 0);
    put(s, "", "empty/marker", new Uint8Array(), "application/octet-stream", 0);
    put(s, "", `long/${"segment-".repeat(48)}end`, enc.encode("a long key"), "text/plain", 0);
    // Keys only Redis clients write: a URL, and bytes that are not UTF-8 (stored as U+10FF80 to U+10FFFF).
    put(s, "cache", "cache:https://example.com//a/../b", enc.encode("<html></html>"), "text/plain", t + 40 * 60_000);
    put(s, "cache", "bin:\u{10FFFF}\u{10FF80}\n", enc.encode("a binary key"), "text/plain", 0);
    put(s, "", "report/2026-12", json({ rows: Array.from({ length: 4000 }, (_, i) => ({ day: i % 31, total: (i * 7919) % 1000 })) }), "application/json", 0);
    for (let i = 1; i <= 40; i++) put(s, "sessions", `sess_${rnd(16)}`, json({ userId: i, createdAt: new Date(t - i * 60_000).toISOString() }), "application/json", t + i * 45_000);
    for (let i = 1; i <= 18; i++) put(s, "cache", `page:/blog/post-${i}`, enc.encode(`<html><body><h1>Post ${i}</h1></body></html>`), "text/html; charset=utf-8", t + 15 * 60_000);
    stores.set(r.id, s);
    schedule();
    return s;
  };

  const statsOf = (s: Store) => {
    let keys = 0;
    let size = 0;
    for (const space of s.spaces.values())
      for (const e of space.values()) {
        keys++;
        size += e.raw.length;
      }
    return { keys, sizeBytes: size, version: s.version, at: new Date(now()).toISOString() };
  };

  /** One tick for every store still deployed: a few writes, the sweeper, then the live totals. */
  function tick() {
    const t = now();
    for (const [id, s] of stores) {
      const r = server.headResource(id);
      if (!r || r.kind !== "kv") continue;
      const visits = s.spaces.get("")?.get("counter/visits");
      if (visits) put(s, "", "counter/visits", enc.encode(String(Number(dec.decode(visits.raw)) + 1 + Math.floor(Math.random() * 20))), visits.ct, 0);
      if (Math.random() < 0.6) put(s, "sessions", `sess_${rnd(16)}`, enc.encode(JSON.stringify({ userId: Math.ceil(Math.random() * 140), createdAt: new Date(t).toISOString() })), "application/json", t + 5 * 60_000);
      for (const [ns, space] of s.spaces) {
        for (const [k, e] of space) if (!live(e, t)) space.delete(k);
        if (!space.size && ns) s.spaces.delete(ns);
      }
      if (s.version === s.published) continue;
      s.published = s.version;
      server.publish(`env.${r.environmentId}`, "kv.stats", id, { case: "json", value: jsonBytes(statsOf(s)) }, false);
    }
  }
  function schedule() {
    if (timer) return;
    const loop = () => {
      timer = setTimeout(() => {
        tick();
        loop();
      }, getSetting("ui.mock.kv_interval"));
    };
    loop();
  }

  async function call<T>(fn: () => T | Promise<T>): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await sleep(lo + Math.random() * Math.max(0, hi - lo));
    if (Math.random() < getSetting("ui.mock.api_failure_rate")) throw new ApiError(503, "The server is busy", "Simulated failure (ui.mock.api_failure_rate). Try again.");
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    return fn();
  }

  const unavailable = (r: Resource) => {
    if (/broken/i.test(r.name)) throw fail(503, "Store unavailable", "The kv/redis instance redis-main is not reachable (dial tcp 10.0.0.5:6379: connection refused).", "Check it in Settings › Components, or move the store to the built-in one (kv.instance).", "store_unavailable");
  };
  const checkKey = (key: string) => {
    const k = keyError(key);
    if (k) throw fail(400, "Invalid key", k, "Keys are 1 to 2048 bytes of UTF-8 (kv.key.max_bytes).", "invalid");
  };
  const checkNs = (ns: string) => {
    const p = namespaceError(ns);
    if (p) throw fail(400, "Invalid namespace", p, "Namespaces are 1 to 128 printable bytes, or empty for the default.", "invalid");
  };
  const entry = (s: Store, ns: string, key: string) => {
    const e = s.spaces.get(ns)?.get(key);
    return e && live(e) ? e : undefined;
  };

  const preview = (e: Entry): string | undefined => {
    if (!e.raw.length) return "";
    if (!isJsonType(e.ct) && !isTextType(e.ct)) return undefined;
    return dec.decode(e.raw.subarray(0, PREVIEW * 4)).slice(0, PREVIEW);
  };
  const row = (ns: string, key: string, e: Entry): KVKey => ({ key, ns, version: e.version, ...(e.expiresAt ? { expiresAt: iso(e.expiresAt) } : {}), size: e.raw.length, contentType: e.ct, ...(preview(e) !== undefined ? { preview: preview(e) } : {}) });
  const valueOf = (ns: string, key: string, e: Entry): KVValue => {
    const base = { key, ns, version: e.version, ...(e.expiresAt ? { expiresAt: iso(e.expiresAt) } : {}), contentType: e.ct, size: e.raw.length };
    if (isJsonType(e.ct))
      try {
        return { ...base, value: JSON.parse(dec.decode(e.raw)) };
      } catch {
        // stored as JSON but not JSON: fall through to the bytes
      }
    if (isTextType(e.ct)) return { ...base, text: dec.decode(e.raw) };
    return { ...base, data: toBase64(e.raw) };
  };
  const conflict = (current: number) =>
    fail(412, "Version mismatch", current ? `Someone else changed the key since you read it (now version ${current}).` : "The key is gone: someone deleted it, or it expired.", "Read it again and retry, or write without a version to overwrite.", "version_mismatch", { currentVersion: current });

  const ndjsonLine = (ns: string, key: string, e: Entry) => {
    const v = valueOf(ns, key, e);
    return JSON.stringify({ ns, key, contentType: e.ct, ...(e.expiresAt ? { expiresAt: e.expiresAt } : {}), ...("value" in v ? { value: v.value } : v.text !== undefined ? { text: v.text } : { data: v.data }) });
  };

  return {
    view: (id) =>
      call(() => {
        const r = res(id);
        const s = get(r);
        const c = cfg(r);
        const rd = redis(r);
        const spaces = [...s.spaces.entries()].map(([name, m]) => ({ name, keys: m.size })).filter((n) => n.keys || !n.name);
        if (!spaces.some((n) => n.name === "")) spaces.push({ name: "", keys: 0 });
        spaces.sort((a, b) => (a.name === "" ? -1 : b.name === "" ? 1 : a.name.localeCompare(b.name)));
        const v: KVView = {
          id,
          name: r.name,
          environmentId: r.environmentId ?? "",
          store: rd ? "redis-main" : "builtin",
          url: `http://localhost:7690/v1/data/kv/${id}`,
          capabilities: { orderedList: !rd, watch: !rd, cas: true, snapshotExport: !rd },
          settings: { valueMaxBytes: c.valueMaxBytes || MiB, defaultTtlMs: c.defaultTtl ?? 0, keyMaxBytes: 2048, listMax: 1000, bulkMax: 100 },
          stats: statsOf(s),
          namespaces: spaces,
          ...(/broken/i.test(r.name) ? { problem: "The kv/redis instance redis-main is not reachable (dial tcp 10.0.0.5:6379: connection refused). Check it in Settings › Components, or move the store to the built-in one (kv.instance)." } : {}),
          tokenGeneration: s.generation,
          graceMs: GRACE,
        };
        return v;
      }),
    keys: (id, q) =>
      call(() => {
        const r = res(id);
        unavailable(r);
        checkNs(q.ns);
        const s = get(r);
        const limit = Math.min(q.limit || 50, 1000);
        const t = now();
        const all = [...(s.spaces.get(q.ns) ?? new Map<string, Entry>()).entries()].filter(([k, e]) => live(e, t) && (!q.prefix || k.startsWith(q.prefix)));
        if (redis(r)) {
          // Like SCAN: no order, an offset cursor, and the previous page's last key again at the top.
          all.sort(([a], [b]) => (hash(a) - hash(b)) || a.localeCompare(b));
          const from = Number(q.cursor || 0);
          const page = all.slice(Math.max(0, from - (from ? 1 : 0)), from + limit);
          return { items: page.map(([k, e]) => row(q.ns, k, e)), next: from + limit < all.length ? String(from + limit) : undefined };
        }
        all.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
        const after = q.cursor ? dec.decode(fromBase64(q.cursor)) : "";
        const rest = after ? all.filter(([k]) => k > after) : all;
        const page = rest.slice(0, limit);
        return { items: page.map(([k, e]) => row(q.ns, k, e)), next: rest.length > limit ? toBase64(enc.encode(page.at(-1)![0])) : undefined };
      }),
    value: (id, ns, key) =>
      call(() => {
        const r = res(id);
        unavailable(r);
        const e = entry(get(r), ns, key);
        if (!e) throw fail(404, "No such key", `“${key}” is not in ${ns || "the default namespace"}: it expired, was deleted, or never existed.`, "Reload the list.", "not_found");
        return valueOf(ns, key, e);
      }),
    put: (id, input) =>
      call(() => {
        const r = res(id);
        unavailable(r);
        const ns = input.ns ?? "";
        checkKey(input.key);
        checkNs(ns);
        const s = get(r);
        const raw = input.data !== undefined ? fromBase64(input.data) : enc.encode(input.text ?? "");
        const max = cfg(r).valueMaxBytes || MiB;
        if (raw.length > max) throw fail(413, "Value too large", `The value is ${raw.length} bytes; ${r.name} takes at most ${max}.`, "Store less, or raise valueMaxBytes in its Settings.", "value_too_large");
        const cur = entry(s, ns, input.key);
        if (input.ifAbsent && cur) throw conflict(cur.version);
        if (input.ifVersion !== undefined && (cur?.version ?? 0) !== input.ifVersion) throw conflict(cur?.version ?? 0);
        const def = cfg(r).defaultTtl ?? 0;
        const expiresAt = input.keepTtl && cur ? cur.expiresAt : input.ttlMs !== undefined ? (input.ttlMs > 0 ? now() + input.ttlMs : 0) : def > 0 ? now() + def : 0;
        const e = put(s, ns, input.key, raw, input.contentType || cur?.ct || "application/octet-stream", expiresAt);
        return { version: e.version, ...(e.expiresAt ? { expiresAt: iso(e.expiresAt) } : {}) };
      }),
    remove: (id, ns, keys, ifVersion) =>
      call(() => {
        const r = res(id);
        unavailable(r);
        if (!keys.length || keys.length > 1000) throw fail(400, "Invalid request", `Delete takes 1 to 1000 keys; this named ${keys.length}.`, "Select fewer keys, or clear the namespace.", "invalid");
        if (ifVersion !== undefined && keys.length !== 1) throw fail(400, "Invalid request", "ifVersion works with one key only.", "Delete one key at a time to check versions.", "invalid");
        const s = get(r);
        if (ifVersion !== undefined) {
          const cur = entry(s, ns, keys[0]!);
          if ((cur?.version ?? 0) !== ifVersion) throw conflict(cur?.version ?? 0);
        }
        const space = s.spaces.get(ns);
        let n = 0;
        for (const k of keys) if (space?.get(k) && live(space.get(k)!) && space.delete(k)) n++;
        if (n) s.version++;
        return n;
      }),
    expire: (id, ns, key, ttlMs) =>
      call(() => {
        const r = res(id);
        unavailable(r);
        if (ttlMs < 0) throw fail(400, "Invalid expiry", "An expiry can't be negative.", "Use 0 for never, or a time from now.", "invalid");
        const s = get(r);
        const e = entry(s, ns, key);
        if (!e) throw fail(404, "No such key", `“${key}” is gone: it expired or was deleted.`, "Reload the list.", "not_found");
        e.expiresAt = ttlMs ? now() + ttlMs : 0;
        e.version = ++s.version;
        return { version: e.version, ...(e.expiresAt ? { expiresAt: iso(e.expiresAt) } : {}) };
      }),
    clear: (id, ns, confirm) =>
      call(() => {
        const r = res(id);
        unavailable(r);
        if (confirm !== r.name) throw fail(400, "Confirm the clear", `Clearing a namespace of ${r.name} cannot be undone.`, `Type the store's name to confirm: "confirm": "${r.name}".`, "confirm_required");
        const s = get(r);
        const n = s.spaces.get(ns)?.size ?? 0;
        if (ns) s.spaces.delete(ns);
        else s.spaces.get("")?.clear();
        if (n) s.version++;
        return n;
      }),
    exportFile: (id, ns) =>
      call(() => {
        const r = res(id);
        unavailable(r);
        const s = get(r);
        const lines: string[] = [];
        for (const [space, m] of s.spaces) if (ns === undefined || space === ns) for (const [k, e] of m) if (live(e)) lines.push(ndjsonLine(space, k, e));
        return new Blob([lines.join("\n") + (lines.length ? "\n" : "")], { type: "application/x-ndjson" });
      }),
    importFile: (id, ns, file, progress) =>
      call(async () => {
        const r = res(id);
        unavailable(r);
        const s = get(r);
        const text = await file.text();
        const lines = text.split("\n");
        const skipped: { line: number; reason: string }[] = [];
        let count = 0;
        const batch = 100;
        for (let i = 0; i < lines.length; i++) {
          if (i % batch === 0) {
            progress?.(i / Math.max(1, lines.length));
            await sleep(30);
          }
          const l = lines[i]!.trim();
          if (!l) continue;
          const skip = (reason: string) => skipped.length < 100 && skipped.push({ line: i + 1, reason });
          let o: { ns?: unknown; key?: unknown; contentType?: unknown; expiresAt?: unknown; value?: unknown; text?: unknown; data?: unknown };
          try {
            o = JSON.parse(l);
          } catch {
            skip("Not JSON: each line must be one JSON object.");
            continue;
          }
          if (typeof o !== "object" || o === null || typeof o.key !== "string") {
            skip('No "key" string.');
            continue;
          }
          const lineNs = typeof o.ns === "string" ? o.ns : ns;
          const bad = keyError(o.key) ?? namespaceError(lineNs);
          if (bad) {
            skip(bad);
            continue;
          }
          const exp = typeof o.expiresAt === "number" ? o.expiresAt : 0;
          if (exp && exp <= now()) {
            skip("Already expired (expiresAt is in the past).");
            continue;
          }
          let raw: Uint8Array;
          let ct = typeof o.contentType === "string" ? o.contentType : "";
          if ("value" in o) {
            raw = enc.encode(JSON.stringify(o.value));
            ct ||= "application/json";
          } else if (typeof o.text === "string") {
            raw = enc.encode(o.text);
            ct ||= "text/plain; charset=utf-8";
          } else if (typeof o.data === "string") {
            try {
              raw = fromBase64(o.data);
            } catch {
              skip('"data" is not base64.');
              continue;
            }
            ct ||= "application/octet-stream";
          } else {
            skip('No "value", "text" or "data".');
            continue;
          }
          put(s, lineNs, o.key, raw, ct, exp);
          count++;
        }
        progress?.(1);
        return { count, skipped };
      }),
    connection: (id) =>
      call(() => {
        const s = get(res(id));
        // Fake tokens: the demo has no signing key.
        return { url: `http://localhost:7690/v1/data/kv/${id}`, token: `kdt_demo_${s.generation}_${rnd(24)}`, readToken: `kdt_demo_read_${s.generation}_${rnd(24)}` };
      }),
    rotate: (id, confirm, redeploy) =>
      call(() => {
        const r = res(id);
        if (confirm !== r.name) throw fail(400, "Confirm the rotation", `A rotation of ${r.name} cannot be undone.`, `Type the store's name to confirm: "confirm": "${r.name}".`, "confirm_required");
        const s = get(r);
        s.generation++;
        // The demo names the services it would redeploy; it does not start deployments.
        const connected = (server.state.resources[r.environmentId ?? ""] ?? []).filter((x) => x.references.includes(id)).map((x) => x.name);
        return { generation: s.generation, redeployed: redeploy ? connected : [], connected };
      }),
  };
}

/** A stable scramble for the redis-like order. */
function hash(s: string): number {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619);
  return h >>> 0;
}
