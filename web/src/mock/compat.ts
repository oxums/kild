// Mock connection strings (?mock=1), after core/api/ops_compat.go: a kv store
// or queue has keys once a deploy turned its string on; new keys, Rotate and
// Revoke act at once and send compat.updated. Keys live in memory and are
// random, never real. The staged part (config.compat) goes through the mock's
// own drafts. shortcut: turning one off leaves the variables that read it, which the server stages for removal.
//
// Try the failure paths: a store or queue whose name contains "blocked" is
// kept off by a setting; one whose name contains "broken" reports a problem.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import type { CompatApi } from "@/compat/api";
import { configOf, refersTo, VARS, type CompatKind } from "@/compat/logic";
import type { CompatKeyView, CompatTraffic, CompatVariable, Supported } from "@/gen/api/types.gen";
import { jsonBytes } from "@/live/frames";
import { getSetting } from "@/settings/store";
import { mockServer } from "./index";
import type { MockServer } from "./server";

type Key = CompatKeyView & { plain: string };
const MASK = "••••••••";
const MAX_KEYS = 20;
const POINTS = 60;
const rnd = (n: number, set = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789") => Array.from({ length: n }, () => set[Math.floor(Math.random() * set.length)]).join("");

const list = (group: string, write: boolean, rows: Record<string, string>): Supported[] => Object.entries(rows).map(([name, summary]) => ({ group, name, summary, write }));
const SUPPORTED: Record<CompatKind, Supported[]> = {
  kv: [
    ...list("Strings", false, { GET: "Reads a value", MGET: "Reads several values at one moment", STRLEN: "A value's length in bytes" }),
    ...list("Strings", true, { APPEND: "Adds to the end of a value", GETDEL: "Reads a value and deletes the key", MSET: "Writes several values, all or none", SET: "Writes a value: EX, PX, EXAT, PXAT, NX, XX, KEEPTTL, GET", SETEX: "Writes a value that expires in seconds", SETNX: "Writes a value if the key is absent" }),
    ...list("Counters", true, { DECR: "Subtracts 1", INCR: "Adds 1", INCRBY: "Adds a whole number", INCRBYFLOAT: "Adds a decimal number" }),
    ...list("Keys", false, { DBSIZE: "How many keys there are", EXISTS: "Counts keys that exist", KEYS: "Lists keys by pattern, up to kv.compat.keys_max", SCAN: "Lists keys a page at a time: MATCH, COUNT, TYPE", TTL: "Seconds until a key expires (-1 never, -2 no key)", TYPE: "string, or none" }),
    ...list("Keys", true, { DEL: "Deletes keys", EXPIRE: "Expires a key in seconds: NX, XX, GT, LT", FLUSHDB: "Deletes every key, where kv.compat.allow_flush is on", PERSIST: "Removes a key's expiry", RENAME: "Renames a key" }),
    ...list("Events", false, { PSUBSCRIBE: "Key changes by pattern", SUBSCRIBE: "Key changes: __keyspace@0__:<key>, __keyevent@0__:<event>" }),
    ...list("Connection", false, { AUTH: "Signs in with a key", CLIENT: "SETNAME, GETNAME, ID, INFO, SETINFO", HELLO: "Picks RESP2 or RESP3, and signs in", INFO: "Server, clients and keyspace sections", PING: "Answers PONG", SELECT: "Database 0 only" }),
  ],
  queue: [
    ...list("Messages", true, {
      ChangeMessageVisibility: "Keep a message longer, or give it back with 0", ChangeMessageVisibilityBatch: "The same for up to 10 messages", DeleteMessage: "A finished message", DeleteMessageBatch: "Up to 10 finished messages",
      ReceiveMessage: "Up to 10 messages, waiting up to 20 seconds", SendMessage: "One message, with a delay, attributes, a group and a deduplication id", SendMessageBatch: "Up to 10 messages",
    }),
    ...list("Queue", false, { CreateQueue: "Answers the URL when the queue exists; it does not make one", GetQueueAttributes: "Counts and settings", GetQueueUrl: "The queue's URL by its name", ListQueues: "The queue this key belongs to" }),
    ...list("Queue", true, { PurgeQueue: "Only with the setting queue.compat.allow_purge" }),
  ],
};

let instance: { server: MockServer; api: CompatApi } | null = null;

/** The mock CompatApi over the running MockServer. */
export function mockCompat(): CompatApi {
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  if (instance?.server !== server) instance = { server, api: createMockCompat(server) };
  return instance.api;
}

export function createMockCompat(server: MockServer, now: () => number = Date.now): CompatApi {
  const keys = new Map<string, Key[]>();
  const iso = (t: number) => new Date(t).toISOString();
  const call = async <T>(fn: () => T): Promise<T> => {
    await new Promise((r) => setTimeout(r, getSetting("ui.mock.latency_min")));
    return structuredClone(fn());
  };
  const res = (id: string): Resource & { kind: CompatKind } => {
    const r = server.headResource(id);
    if (!r) throw new ApiError(404, "Not found", "It is staged but not deployed yet, or it was deleted. Deploy it first.", "not_found");
    if (r.kind !== "kv" && r.kind !== "queue") throw new ApiError(404, "No connection string", `${r.name} is a ${r.kind}. Key-value stores and queues have connection strings.`, "no_connection_string");
    return r as Resource & { kind: CompatKind };
  };
  const make = (kind: CompatKind, o: Partial<Key>): Key => ({
    id: kind === "kv" ? `kvk_${rnd(16)}` : `KILD${rnd(16, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567")}`,
    name: "",
    permission: "readwrite",
    primary: false,
    createdAt: iso(now()),
    plain: `mock${rnd(36)}`,
    ...o,
  });
  const keysOf = (r: Resource & { kind: CompatKind }): Key[] => {
    let l = keys.get(r.id);
    if (!l && configOf(r.config).enabled) keys.set(r.id, (l = [make(r.kind, { name: "First key", primary: true })]));
    return l ?? [];
  };
  const values = (r: Resource & { kind: CompatKind }, id: string, secret: string): Record<string, string> => {
    const c = configOf(r.config);
    const host = r.hostname || r.name.toLowerCase().replace(/[^a-z0-9]+/g, "-");
    if (r.kind === "kv") {
      const h = `kv-${host}.internal`;
      return { REDIS_URL: `redis://default:${secret}@${h}:6379/0`, REDIS_HOST: h, REDIS_PORT: "6379", REDIS_PASSWORD: secret, ...(c.public ? { REDIS_PUBLIC_URL: `rediss://default:${secret}@kv-${host}-m4c7q2xa.apps.example.com:443/0` } : {}) };
    }
    const path = `/200000000042/${r.name.replace(/[^\w-]/g, "-")}${c.fifo ? ".fifo" : ""}`;
    const pair = (p: string) => ({ [`${p}_ACCESS_KEY_ID`]: id, [`${p}_SECRET_ACCESS_KEY`]: secret });
    return { SQS_QUEUE_URL: `http://kild-queue.internal${path}`, AWS_ENDPOINT_URL_SQS: "http://kild-queue.internal", AWS_REGION: "us-east-1", ...pair("AWS"), ...pair("SQS"), ...(c.public ? { SQS_PUBLIC_QUEUE_URL: `https://kild.example.com/sqs${path}` } : {}) };
  };
  const pub = (key: Key): CompatKeyView => {
    const { plain: _plain, ...k } = key;
    return k;
  };
  const changed = (r: Resource) => server.publish(`env.${r.environmentId}`, "compat.updated", r.id, { case: "json", value: jsonBytes({ id: r.id }) }, false);
  /** Services whose variables read the string. */
  const connected = (r: Resource & { kind: CompatKind }) =>
    (server.state.resources[r.environmentId] ?? []).filter((s) => (server.state.variables[s.id] ?? []).some((v) => VARS[r.kind].some((k) => refersTo(v.value, r, k))));
  const redeploy = (r: Resource & { kind: CompatKind }, on: boolean) => {
    const all = connected(r);
    if (on) for (const s of all) server.createDeployment(s.id, { title: `${r.name} got a new connection string key: redeploy` });
    return { connected: all.map((s) => s.name), redeployed: on ? all.map((s) => s.name) : [] };
  };
  const room = (r: Resource, l: Key[]) => {
    if (l.length >= MAX_KEYS) throw new ApiError(409, "Too many keys", `${r.name} has ${l.length} keys, the limit (compat.keys.max). Revoke one that is not used, or raise the setting.`, "too_many_keys");
  };
  const secret = (r: Resource & { kind: CompatKind }, k: Key) => ({ key: pub(k), values: values(r, k.id, k.plain) });

  return {
    get: (id) =>
      call(() => {
        const r = res(id);
        const c = configOf(r.config);
        const l = keysOf(r);
        const setting = `${r.kind}.compat.enabled`;
        const primary = l.find((k) => k.primary);
        if (primary && c.enabled) primary.lastUsedAt = iso(now() - 4000);
        const variables: CompatVariable[] = Object.entries(values(r, primary?.id ?? MASK, MASK)).map(([name, value]) => ({ name, value, secret: value.includes(MASK) && !name.endsWith("_KEY_ID"), about: `${name} for ${r.kind === "kv" ? "Redis" : "SQS"} clients` }));
        return {
          id, name: r.name, kind: r.kind, environmentId: r.environmentId, enabled: c.enabled, public: c.public, fifo: c.fifo, addresses: c.addresses, setting,
          ...(/blocked/i.test(r.name) ? { blocked: `an admin turned connection strings off with setting ${setting}. Turn it on: kild config set ${setting} true` } : {}),
          ...(c.enabled && /broken/i.test(r.name) ? { problem: "The network component net-bridge is not running, so the private name does not answer. Start it in Settings › Components." } : {}),
          variables, keys: l.map(pub), maxKeys: MAX_KEYS, supported: SUPPORTED[r.kind],
        };
      }),
    traffic: (id) =>
      call((): CompatTraffic => {
        const r = res(id);
        if (!configOf(r.config).enabled) return { points: [], clients: 0, refused: [] };
        const step = 5000;
        const end = Math.floor(now() / step);
        const points = Array.from({ length: POINTS }, (_, i) => {
          const n = end - POINTS + 1 + i; // from the clock, so a point keeps its value between reads
          const requests = 40 + 22 * Math.sin(n / 7) + 9 * Math.sin(n / 2.3);
          return { at: iso(n * step), requests, refused: n % 17 === 0 ? 1.4 : 0, errors: 0, bytesIn: requests * 90, bytesOut: requests * 340, clients: r.kind === "kv" ? 6 + (Math.floor(n / 9) % 3) : 0 };
        });
        const refused = r.kind === "kv" ? [{ name: "HGETALL", count: 214, last: iso(now() - 40_000) }, { name: "LPUSH", count: 12, last: iso(now() - 3_600_000) }] : [{ name: "TagQueue", count: 3, last: iso(now() - 7_200_000) }];
        return { points, clients: points.at(-1)!.clients, refused };
      }),
    reveal: (id, key) =>
      call(() => {
        const r = res(id);
        if (!configOf(r.config).enabled) throw new ApiError(409, "The connection string is off", `Turn it on in the Settings of ${r.name}, under Connection string, and deploy the change: its first key is made then.`, "compat_not_on");
        const k = keysOf(r).find((x) => (key ? x.id === key : x.primary));
        if (!k) throw new ApiError(404, "No such key", "It may have been revoked. List the keys again.", "no_such_key");
        return secret(r, k);
      }),
    createKey: (id, body) =>
      call(() => {
        const r = res(id);
        const l = keysOf(r);
        room(r, l);
        if (r.kind === "queue" && body.permission === "read") throw new ApiError(422, "A queue key can't be read-only", "Receiving a message changes the queue, so its keys always read and write. Leave the permission out.", "queue_key_permission");
        const k = make(r.kind, { name: body.name?.trim() || `Key ${iso(now()).slice(0, 16).replace("T", " ")}`, permission: body.permission ?? "readwrite" });
        keys.set(id, [...l, k]);
        changed(r);
        return secret(r, k);
      }),
    rotate: (id, again) =>
      call(() => {
        const r = res(id);
        const l = keysOf(r);
        room(r, l);
        const old = l.find((k) => k.primary)?.id;
        const k = make(r.kind, { name: `Rotated ${iso(now()).slice(0, 16).replace("T", " ")}`, primary: true });
        keys.set(id, [...l.map((x) => ({ ...x, primary: false })), k]);
        changed(r);
        return { key: pub(k), old, ...redeploy(r, again) };
      }),
    revoke: (id, key, again) =>
      call(() => {
        const r = res(id);
        const l = keysOf(r);
        const gone = l.find((k) => k.id === key);
        if (!gone) throw new ApiError(404, "No such key", `${r.name} has no key ${key} (revoked already?).`, "no_such_key");
        let rest = l.filter((k) => k !== gone);
        if (gone.primary) {
          const next = rest.findLast((k) => k.permission === "readwrite") ?? make(r.kind, { name: `Key ${iso(now()).slice(0, 16).replace("T", " ")}` });
          rest = [...rest.filter((k) => k !== next), { ...next, primary: true }].toSorted((a, b) => a.createdAt.localeCompare(b.createdAt));
        }
        keys.set(id, rest);
        changed(r);
        return { key: pub(rest.find((k) => k.primary)!), ...(gone.primary ? redeploy(r, again) : { connected: [], redeployed: [] }) };
      }),
  };
}
