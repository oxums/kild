// The in-browser queue backend (?mock=1), faithful to core/api/ops_queues.go
// and web/src/queues/types.ts. A queue resource gets its messages once it is
// deployed (in the head, like core/queues reconcile); a staged one answers
// 404 like the server. Messages live in memory: a reload starts from a fresh
// seed. Every ui.mock.queue_interval each known queue publishes some
// messages, consumers take some, a few fail into the dead letters, and a
// queue.stats event goes out on env.<id> like core/queues stats.go.
//
// Try the failure paths: a queue whose name contains "broken" reports a
// storage problem; a body containing "poison" goes straight to the dead letters.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { jsonBytes } from "@/live/frames";
import type { QueuesApi } from "@/queues/api";
import { toBase64 } from "@/queues/logic";
import type { MessageState, QueueMessage, QueuePushState, QueueSample, QueueView } from "@/queues/types";
import { getSetting } from "@/settings/store";
import { mockServer } from "./index";
import type { MockServer } from "./server";

interface Msg {
  id: string;
  seq: number;
  state: MessageState;
  contentType: string;
  raw: Uint8Array;
  group?: string;
  dedupId?: string;
  attributes?: QueueMessage["attributes"];
  attempts: number;
  lastError?: string;
  visibleAt: number;
  createdAt: number;
}
interface Q {
  seq: number;
  msgs: Msg[];
  samples: QueueSample[];
  generation: number;
  totals: { published: number; acked: number; failed: number };
}

const MAX_ATTEMPTS = 5;
const VISIBILITY = 30_000;
const DEDUP = 5 * 60_000;
const GRACE = 7 * 24 * 3_600_000;
const POINTS = 240;
const enc = new TextEncoder();
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const rnd = (n: number) => Array.from({ length: n }, () => "abcdefghijklmnopqrstuvwxyz0123456789"[Math.floor(Math.random() * 36)]).join("");
const fail = (status: number, what: string, why: string, fix: string, code?: string) => new ApiError(status, what, `${why} ${fix}`, code);

const kinds = ["email.send", "image.resize", "invoice.render", "webhook.deliver"];
function seedBody(i: number): { ct: string; raw: Uint8Array } {
  if (i % 11 === 7) return { ct: "application/octet-stream", raw: Uint8Array.from({ length: 48 }, (_, k) => (k * 37 + i) % 256) };
  if (i % 7 === 3) return { ct: "text/plain; charset=utf-8", raw: enc.encode(`resize uploads/${i}.png to 512x512`) };
  return { ct: "application/json", raw: enc.encode(JSON.stringify({ type: kinds[i % kinds.length], id: `job_${1000 + i}`, attempt: 1, payload: { to: `user${i}@example.com`, priority: i % 3 ? "normal" : "high" } })) };
}

let instance: QueuesApi | null = null;

/** The mock QueuesApi over the running MockServer. */
export function mockQueues(): QueuesApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockQueues(server));
}

export function createMockQueues(server: MockServer, now: () => number = Date.now): QueuesApi {
  const queues = new Map<string, Q>();
  let timer: ReturnType<typeof setTimeout> | null = null;

  const res = (id: string): Resource => {
    const r = server.headResource(id);
    if (!r) {
      const staged = server.state.environments.some((e) => server.draftResources(e.id).some((x) => x.id === id));
      throw staged
        ? fail(404, "No such queue", "It is staged but not deployed, so its storage does not exist yet.", "Deploy it first (Review in the canvas bar).", "not_found")
        : fail(404, "No such queue", `There is no queue ${id} in this Kild.`, "Pick a queue on the canvas.", "not_found");
    }
    if (r.kind !== "queue") throw fail(404, "Not a queue", `${r.name} is a ${r.kind}.`, "Queue operations take a queue resource's id.", "not_a_queue");
    return r;
  };

  const make = (q: Q, body: { ct: string; raw: Uint8Array }, at: number, o: Partial<Msg> = {}): Msg => ({
    id: `msg_${rnd(10)}`,
    seq: ++q.seq,
    state: "ready",
    contentType: body.ct,
    raw: body.raw,
    attempts: 0,
    visibleAt: at,
    createdAt: at,
    ...o,
  });

  const sampleOf = (q: Q, t: number, prev?: QueueSample): QueueSample => {
    const ready = q.msgs.filter((m) => m.state === "ready");
    const visible = ready.filter((m) => m.visibleAt <= t);
    const dt = prev ? Math.max(1, (t - Date.parse(prev.at)) / 1000) : getSetting("ui.mock.queue_interval") / 1000;
    return {
      at: new Date(t).toISOString(),
      ready: ready.length,
      inflight: q.msgs.filter((m) => m.state === "inflight").length,
      dead: q.msgs.filter((m) => m.state === "dead").length,
      delayed: ready.length - visible.length,
      oldestAgeMs: visible.length ? t - Math.min(...visible.map((m) => m.createdAt)) : 0,
      published: q.totals.published / dt,
      acked: q.totals.acked / dt,
      failed: q.totals.failed / dt,
      sizeBytes: q.msgs.reduce((n, m) => n + m.raw.length, 0),
    };
  };

  const get = (r: Resource): Q => {
    let q = queues.get(r.id);
    if (q) return q;
    const t = now();
    q = { seq: 0, msgs: [], samples: [], generation: 0, totals: { published: 0, acked: 0, failed: 0 } };
    if (/empty/i.test(r.name)) return queues.set(r.id, q), q; // the state right after a deploy
    for (let i = 0; i < 36; i++) q.msgs.push(make(q, seedBody(i), t - (36 - i) * 47_000, i % 6 ? {} : { attributes: { source: { type: "String", value: "checkout" }, retries: { type: "Number", value: String(i) }, digest: { type: "Binary", data: "3q2+7w==" } } }));
    for (const m of q.msgs.slice(0, 2)) Object.assign(m, { state: "inflight", attempts: 1, visibleAt: t + VISIBILITY });
    for (const m of q.msgs.slice(2, 5)) Object.assign(m, { state: "dead", attempts: MAX_ATTEMPTS, lastError: "POST /jobs answered 500: TypeError: Cannot read properties of undefined (reading 'to')" });
    q.msgs[6]!.visibleAt = t + 90_000; // one delayed message
    // An hour of history: a daily-ish wave with noise, so the charts have a shape.
    const every = 15_000;
    for (let k = POINTS - 1; k >= 0; k--) {
      const at = t - k * every;
      const wave = 18 + 14 * Math.sin(k / 18) + Math.random() * 6;
      q.samples.push({
        at: new Date(at).toISOString(),
        ready: Math.round(wave),
        inflight: Math.round(2 + Math.random() * 3),
        dead: k > 80 ? 1 : 3,
        delayed: k % 40 < 3 ? 1 : 0,
        oldestAgeMs: Math.round(wave * 2500),
        published: +(2 + Math.random() * 1.5).toFixed(2),
        acked: +(1.8 + Math.random() * 1.5).toFixed(2),
        failed: Math.random() < 0.1 ? 0.07 : 0,
        sizeBytes: Math.round(wave * 180),
      });
    }
    queues.set(r.id, q);
    schedule();
    return q;
  };

  /** One tick for every queue still deployed: traffic, then a sample and its live event. */
  function tick() {
    const t = now();
    for (const [id, q] of queues) {
      const r = server.headResource(id);
      if (!r || r.kind !== "queue") continue;
      q.totals = { published: 0, acked: 0, failed: 0 };
      for (const m of q.msgs) if (m.state === "inflight" && m.visibleAt <= t) Object.assign(m, { state: "ready" }); // visibility ran out
      const pub = Math.floor(Math.random() * 6);
      for (let i = 0; i < pub; i++) q.msgs.push(make(q, seedBody(q.seq + i), t));
      q.totals.published = pub;
      const ready = q.msgs.filter((m) => m.state === "ready" && m.visibleAt <= t);
      for (const m of ready.slice(0, Math.floor(Math.random() * 6))) {
        if (Math.random() < 0.08) {
          m.attempts++;
          m.lastError = "POST /jobs answered 503: upstream timed out";
          q.totals.failed++;
          if (m.attempts >= MAX_ATTEMPTS) m.state = "dead";
          else m.visibleAt = t + 2 ** m.attempts * 1000;
        } else {
          q.msgs.splice(q.msgs.indexOf(m), 1);
          q.totals.acked++;
        }
      }
      const s = sampleOf(q, t, q.samples.at(-1));
      q.samples.push(s);
      if (q.samples.length > POINTS) q.samples.splice(0, q.samples.length - POINTS);
      server.publish(`env.${r.environmentId}`, "queue.stats", id, { case: "json", value: jsonBytes({ queue: id, sample: s, consumers: 1 }) }, false);
    }
  }
  function schedule() {
    if (timer) return;
    const loop = () => {
      timer = setTimeout(() => {
        tick();
        loop();
      }, getSetting("ui.mock.queue_interval"));
    };
    loop();
  }

  async function call<T>(fn: () => T): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await sleep(lo + Math.random() * Math.max(0, hi - lo));
    if (Math.random() < getSetting("ui.mock.api_failure_rate")) throw new ApiError(503, "The server is busy", "Simulated failure (ui.mock.api_failure_rate). Try again.");
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    return fn();
  }

  const view = (m: Msg): QueueMessage => {
    let body: unknown;
    if (m.contentType.startsWith("application/json"))
      try {
        body = JSON.parse(new TextDecoder().decode(m.raw));
      } catch {
        body = undefined;
      }
    return {
      id: m.id,
      seq: m.seq,
      state: m.state,
      contentType: m.contentType,
      ...(body !== undefined ? { body } : m.raw.length ? { data: toBase64(m.raw) } : {}),
      size: m.raw.length,
      group: m.group,
      dedupId: m.dedupId,
      attributes: m.attributes,
      attempts: m.attempts,
      maxAttempts: MAX_ATTEMPTS,
      lastError: m.lastError,
      visibleAt: new Date(m.visibleAt).toISOString(),
      createdAt: new Date(m.createdAt).toISOString(),
    };
  };

  const confirmName = (r: Resource, confirm: string, what: string) => {
    if (confirm !== r.name) throw fail(400, `Confirm the ${what}`, `A ${what} of ${r.name} cannot be undone.`, `Type the queue's name to confirm: "confirm": "${r.name}".`, "confirm_required");
  };

  return {
    view: (id) =>
      call(() => {
        const r = res(id);
        const q = get(r);
        const s = { ...sampleOf(q, now()), ...(q.samples.at(-1) ? { published: q.samples.at(-1)!.published, acked: q.samples.at(-1)!.acked, failed: q.samples.at(-1)!.failed } : {}) };
        const cfg = (r.config ?? {}) as { push?: { target?: string }[] };
        const push: QueuePushState[] = (cfg.push ?? [])
          .filter((p) => p.target)
          .map((p) => {
            const t = server.headResource(p.target!);
            return t
              ? { target: p.target!, state: "running", delivered: 120 + q.seq, failed: 3, at: new Date(now()).toISOString() }
              : { target: p.target!, state: "paused", message: "The target was deleted. Pick another one in Settings › Push, or remove this target.", delivered: 0, failed: 0, at: new Date(now()).toISOString() };
          });
        const v: QueueView = {
          id,
          name: r.name,
          environmentId: r.environmentId ?? "",
          store: "builtin",
          url: `http://localhost:7690/v1/data/queues/${id}`,
          ordering: true,
          settings: { visibilityMs: VISIBILITY, maxAttempts: MAX_ATTEMPTS, retryBaseMs: 1000, retryMaxMs: 300_000, delayMs: 0, dedupWindowMs: DEDUP, maxBytes: 256 << 10 },
          stats: s,
          total: s.ready + s.inflight + s.dead,
          ...(/broken/i.test(r.name) ? { problem: "The q/redis instance redis-main is not reachable (dial tcp 10.0.0.5:6379: connection refused). Check it in Settings › Components, or move the queue to the built-in store (queue.instance)." } : {}),
          push,
          consumers: [{ client: "10.42.0.7 · kild-queue-client/1.0 (node 22)", lastPull: new Date(now() - 4000).toISOString(), pulls: 1200 + q.seq * 3, waiting: true }],
          functions: [],
          tokenGeneration: q.generation,
          graceMs: GRACE,
        };
        return v;
      }),
    messages: (id, o = {}) =>
      call(() => {
        const q = get(res(id));
        const limit = o.limit || 50;
        const all = q.msgs.filter((m) => (!o.state || m.state === o.state) && (!o.message || m.id === o.message) && m.seq > (o.after ?? 0)).sort((a, b) => a.seq - b.seq);
        const page = all.slice(0, limit);
        return { items: page.map(view), next: all.length > limit ? page.at(-1)!.seq : undefined };
      }),
    send: (id, input) =>
      call(() => {
        const r = res(id);
        const q = get(r);
        const raw = enc.encode(input.body);
        if (raw.length > 256 << 10) throw fail(400, "Invalid request", `The message is ${raw.length} bytes; ${r.name} takes at most 262144.`, "Send a smaller one, or raise Largest message in its Settings.", "invalid");
        const t = now();
        const dup = input.dedupId ? q.msgs.find((m) => m.dedupId === input.dedupId && t - m.createdAt < DEDUP) : undefined;
        if (dup) return { id: dup.id, duplicate: true };
        let ct = input.contentType;
        if (!ct) {
          try {
            JSON.parse(input.body);
            ct = "application/json";
          } catch {
            ct = "text/plain; charset=utf-8";
          }
        }
        const m = make(q, { ct, raw }, t, { group: input.group, dedupId: input.dedupId, visibleAt: t + (input.delayMs ?? 0) });
        if (/poison/i.test(input.body)) Object.assign(m, { state: "dead", attempts: MAX_ATTEMPTS, lastError: "POST /jobs answered 500: poison message (mock)" });
        q.msgs.push(m);
        return { id: m.id, duplicate: false };
      }),
    requeue: (id, ids) =>
      call(() => {
        const q = get(res(id));
        let n = 0;
        for (const m of q.msgs)
          if (m.state === "dead" && (!ids?.length || ids.includes(m.id))) {
            Object.assign(m, { state: "ready", attempts: 0, lastError: undefined, visibleAt: now() });
            n++;
          }
        return n;
      }),
    deadLetter: (id, ids, reason) =>
      call(() => {
        if (!ids.length) throw fail(400, "No messages", "Nothing was named.", "Name the messages to move (ids), from Peek.", "invalid");
        const q = get(res(id));
        let n = 0;
        for (const m of q.msgs)
          if (m.state !== "dead" && ids.includes(m.id)) {
            Object.assign(m, { state: "dead", lastError: reason || "moved to the dead letters by hand" });
            n++;
          }
        return n;
      }),
    purge: (id, state, confirm) =>
      call(() => {
        const r = res(id);
        confirmName(r, confirm, "purge");
        const q = get(r);
        const before = q.msgs.length;
        q.msgs = q.msgs.filter((m) => state !== "" && m.state !== state);
        return before - q.msgs.length;
      }),
    metrics: (id) => call(() => [...get(res(id)).samples]),
    connection: (id) =>
      call(() => {
        const q = get(res(id));
        // Fake tokens: the demo has no signing key.
        return { url: `http://localhost:7690/v1/data/queues/${id}`, token: `kq_demo_${q.generation}_${rnd(24)}`, publishToken: `kq_demo_pub_${q.generation}_${rnd(24)}` };
      }),
    rotate: (id, confirm, redeploy) =>
      call(() => {
        const r = res(id);
        confirmName(r, confirm, "rotation");
        const q = get(r);
        q.generation++;
        // The demo names the services it would redeploy; it does not start deployments.
        const connected = (server.state.resources[r.environmentId ?? ""] ?? []).filter((x) => x.references.includes(id)).map((x) => x.name);
        return { generation: q.generation, redeployed: redeploy ? connected : [], connected };
      }),
  };
}
