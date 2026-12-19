// The in-browser monitors backend (?mock=1), faithful to core/monitors and
// ops_monitors.go: seeded monitors in every alert state, Test evaluated
// against the mock telemetry, ack / silence with history, the alerts feed and
// live events (monitor.created/updated/deleted/state) on project.<id>.
//
// Failure paths: an uptime URL containing "down" fails its check; a query
// without a metric name answers 422; deleting without the exact name answers
// 428; acknowledging an alert that isn't firing answers 409.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { createMockTelemetry } from "@/traces/mock";
import type { MonitorsApi } from "./api";
import type { AlertEvent, AlertState, AlertStateName, CheckResult, Monitor, MonitorInput } from "./types";

interface State {
  monitors: Monitor[];
  events: AlertEvent[];
}

const M = 60_000;
const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const rid = (p: string) => `${p}_${Math.random().toString(36).slice(2, 12)}`;
const invalid = (detail: string) => new ApiError(422, "The monitor isn't valid", detail, "invalid");

export function normalize(m: MonitorInput): MonitorInput {
  const out = clone(m);
  out.name = (out.name ?? "").trim();
  if (!out.name) throw invalid("Name the monitor.");
  if (!["metric", "logs", "absence", "uptime", "query"].includes(out.kind)) throw invalid(`Kind “${out.kind}”: use metric, logs, absence, uptime or query.`);
  if (out.kind === "metric" && (!out.query?.trim() || out.query.trim().split(/\s+/)[0]!.includes("="))) throw invalid("A metric monitor's query starts with the metric name, like: cpu service=…");
  if (out.kind === "uptime") {
    if (!/^https?:\/\/\S+$/.test(out.url ?? "")) throw invalid(`URL “${out.url ?? ""}”: use an http:// or https:// address, like https://example.com/health.`);
  }
  if (out.intervalSeconds && out.intervalSeconds < 10) throw invalid(`Interval ${out.intervalSeconds}s: monitors may not run more often than every 10s (setting monitors.min_interval).`);
  out.op ||= ">";
  out.severity ||= "warning";
  return out;
}

const cmp = (v: number, op: string, t: number) => (op === ">=" ? v >= t : op === "<" ? v < t : op === "<=" ? v <= t : op === "==" ? v === t : op === "!=" ? v !== t : v > t);

let instance: MonitorsApi | null = null;
export function mockMonitors(): MonitorsApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockMonitors(server));
}

function seed(server: MockServer): State {
  const now = Date.now();
  const pid = server.state.projects[0]?.id ?? "prj_example";
  const env = server.state.environments.find((e) => e.projectId === pid);
  const svc = (env ? server.state.resources[env.id] ?? [] : []).find((r) => r.kind !== "volume");
  const mk = (o: Partial<Monitor> & Pick<Monitor, "name" | "kind">, state: AlertStateName, message: string, value: number, ago: number): Monitor => ({
    id: rid("mon"),
    projectId: pid,
    environmentId: env?.id,
    enabled: state !== "paused",
    notify: true,
    severity: "warning",
    op: ">",
    createdAt: iso(now - 7 * 24 * 60 * M),
    updatedAt: iso(now - ago),
    ...o,
    state: { state, since: iso(now - ago), value, hasValue: true, message, lastEval: iso(now - 20_000), ...(state === "firing" ? { firedAt: iso(now - ago) } : {}) },
  });
  const monitors = [
    mk({ name: "API error spike", kind: "logs", query: `level>=error${svc ? ` service=${svc.id}` : ""}`, threshold: 20, windowSeconds: 300, severity: "critical", serviceId: svc?.id }, "firing", "37 matching lines in the last 5m (threshold > 20).", 37, 12 * M),
    mk({ name: "Memory high", kind: "metric", query: "memory", aggregate: "avg", across: "each", threshold: 400e6, recoverThreshold: 350e6, windowSeconds: 300, forSeconds: 300 }, "pending", "memory avg 412MB over 5m (threshold > 400MB); fires after 5m.", 412e6, 2 * M),
    mk({ name: "Homepage up", kind: "uptime", url: "https://example.com/", method: "GET", expectStatus: "200-399", threshold: 2000, intervalSeconds: 60 }, "ok", "200 in 184ms.", 184, 3 * 24 * 60 * M),
    mk({ name: "Metrics arriving", kind: "absence", query: "cpu", signal: "metrics", windowSeconds: 600 }, "ok", "Data arrived 12s ago.", 1, 2 * 24 * 60 * M),
    mk({ name: "Disk writes", kind: "metric", query: "io_write_bps", aggregate: "max", threshold: 50e6 }, "paused", "Disabled.", 0, 30 * M),
  ];
  const f = monitors[0]!;
  const events: AlertEvent[] = [
    { id: rid("evt"), monitorId: f.id, kind: "state", from: "pending", to: "firing", value: 37, message: f.state!.message, time: iso(now - 12 * M) },
    { id: rid("evt"), monitorId: f.id, kind: "state", from: "ok", to: "pending", value: 24, message: "24 matching lines in the last 5m (threshold > 20).", time: iso(now - 14 * M) },
    { id: rid("evt"), monitorId: f.id, kind: "state", from: "resolving", to: "ok", value: 4, message: "4 matching lines in the last 5m.", time: iso(now - 26 * 60 * M) },
    { id: rid("evt"), monitorId: f.id, kind: "state", from: "firing", to: "resolving", value: 6, time: iso(now - 26 * 60 * M - 5 * M) },
    { id: rid("evt"), monitorId: monitors[1]!.id, kind: "state", from: "ok", to: "pending", value: 412e6, message: monitors[1]!.state!.message, time: iso(now - 2 * M) },
  ];
  return { monitors, events };
}

export function createMockMonitors(server: MockServer, opts: { latency?: number } = {}): MonitorsApi {
  const holder = server.state as typeof server.state & { monitors?: State };
  const st = () => (holder.monitors ??= seed(server));
  const tel = createMockTelemetry(server, { latency: 0 });
  const wait = () => sleep(opts.latency ?? 100 + Math.random() * 150);
  const emit = (projectId: string, kind: string, id: string, body: unknown) => server.publish(`project.${projectId}`, kind, id, { case: "json", value: jsonBytes(body) });
  const find = (projectId: string, id: string) => {
    const m = st().monitors.find((x) => x.id === id && x.projectId === projectId);
    if (!m) throw new ApiError(404, "Monitor not found", `No monitor ${id} in this project. It may have been deleted; reload the list.`, "not_found");
    return m;
  };
  const record = (m: Monitor, e: Omit<AlertEvent, "id" | "monitorId" | "time">) => {
    st().events.unshift({ id: rid("evt"), monitorId: m.id, time: new Date().toISOString(), ...e });
  };
  const setState = (m: Monitor, patch: Partial<AlertState>) => {
    m.state = { ...(m.state ?? { state: "ok", since: iso(Date.now()), value: 0, hasValue: false }), ...patch };
    server.persist();
    emit(m.projectId, "monitor.state", m.id, { id: m.id, state: m.state });
    return clone(m.state);
  };

  async function check(projectId: string, m: MonitorInput, firing: boolean): Promise<CheckResult> {
    const now = Date.now();
    const win = (m.windowSeconds || 300) * 1000;
    const thr = firing && m.recoverThreshold !== undefined ? m.recoverThreshold : (m.threshold ?? 0);
    const op = m.op || ">";
    try {
      if (m.kind === "uptime") {
        const down = /down/.test(m.url ?? "");
        const ms = down ? 0 : 80 + Math.round(Math.random() * 300);
        if (down) return { breach: true, value: 0, hasValue: false, message: `GET ${m.url} failed: connection refused.` };
        return { breach: !!m.threshold && ms > m.threshold, value: ms, hasValue: true, message: `200 in ${ms}ms${m.threshold ? ` (slowest allowed ${m.threshold}ms)` : ""}.` };
      }
      if (m.kind === "logs" || (m.kind === "absence" && m.signal === "logs")) {
        const c = await tel.logCount(projectId, { q: m.query, environment: m.environmentId, start: now - win, end: now });
        if (m.kind === "absence") return { breach: c.total === 0, value: c.total, hasValue: c.total > 0, message: c.total ? `${c.total} lines in the window: logs are arriving.` : `No log lines in the last ${win / M}m.` };
        return { breach: cmp(c.total, op, thr), value: c.total, hasValue: true, message: `${c.total} matching lines in the last ${win / M}m (threshold ${op} ${thr}).` };
      }
      if (m.kind === "query") {
        const { queryApi } = await import("@/explorer/api");
        const r = await queryApi.run(projectId, { query: m.query ?? "", environment: m.environmentId, start: now - win, end: now, whole: true });
        const per = r.series.map((x) => x.points.at(-1)?.[1]).filter((v): v is number => v !== undefined);
        if (!per.length) return { breach: false, value: 0, hasValue: false, message: `No data for ${m.query} in the last ${win / M}m.` };
        const value = m.across === "sum" ? per.reduce((a, b) => a + b, 0) : m.across === "avg" ? per.reduce((a, b) => a + b, 0) / per.length : Math.max(...per);
        return { breach: m.across === "sum" || m.across === "avg" ? cmp(value, op, thr) : per.some((v) => cmp(v, op, thr)), value, hasValue: true, message: `${m.query} is ${value.toPrecision(3)}${r.unit ? ` ${r.unit}` : ""} over ${win / M}m (threshold ${op} ${thr}).` };
      }
      const series = await tel.metrics(projectId, { q: m.query ?? "", environment: m.environmentId, start: now - win, end: now, aggregate: "none" });
      const vals = series.map((s) => (s.points ?? []).map((p) => p[1]));
      if (m.kind === "absence") return { breach: !vals.some((v) => v.length), value: vals.length, hasValue: vals.some((v) => v.length), message: vals.some((v) => v.length) ? "Data is arriving." : `No samples in the last ${win / M}m.` };
      const reduce = (v: number[]) => (m.aggregate === "max" ? Math.max(...v) : m.aggregate === "min" ? Math.min(...v) : m.aggregate === "sum" ? v.reduce((a, b) => a + b, 0) : m.aggregate === "last" ? (v.at(-1) ?? 0) : v.reduce((a, b) => a + b, 0) / (v.length || 1));
      const per = vals.filter((v) => v.length).map(reduce);
      if (!per.length) return { breach: false, value: 0, hasValue: false, message: `No samples for “${m.query}” in the last ${win / M}m. Check the metric name and filters.` };
      const value = m.across === "sum" ? per.reduce((a, b) => a + b, 0) : m.across === "avg" ? per.reduce((a, b) => a + b, 0) / per.length : Math.max(...per);
      return { breach: m.across === "sum" || m.across === "avg" ? cmp(value, op, thr) : per.some((v) => cmp(v, op, thr)), value, hasValue: true, message: `${m.query} ${m.aggregate || "avg"} ${value.toPrecision(3)} over ${win / M}m (threshold ${op} ${thr}).` };
    } catch (err) {
      return { breach: false, value: 0, hasValue: false, message: "", error: err instanceof ApiError ? `${err.message}: ${err.detail ?? ""}` : String(err) };
    }
  }

  return {
    async list(projectId) {
      await wait();
      const rank: Record<string, number> = { firing: 0, resolving: 1, pending: 2, ok: 3, paused: 4 };
      return clone(st().monitors.filter((m) => m.projectId === projectId)).sort((a, b) => (rank[a.state?.state ?? "ok"] ?? 3) - (rank[b.state?.state ?? "ok"] ?? 3) || a.name.localeCompare(b.name));
    },
    async get(projectId, id) {
      await wait();
      return clone(find(projectId, id));
    },
    async create(projectId, input) {
      await wait();
      const n = normalize(input);
      if (st().monitors.filter((m) => m.projectId === projectId).length >= 100) throw invalid("This project already has 100 monitors, the limit (setting monitors.max_per_project).");
      const now = new Date().toISOString();
      const m: Monitor = { ...n, id: rid("mon"), projectId, createdBy: server.state.user.id, createdAt: now, updatedAt: now };
      const r = n.enabled ? await check(projectId, n, false) : null;
      m.state = { state: !n.enabled ? "paused" : r?.breach ? (n.forSeconds ? "pending" : "firing") : "ok", since: now, value: r?.value ?? 0, hasValue: !!r?.hasValue, message: r?.message, error: r?.error, lastEval: now };
      st().monitors.push(m);
      server.persist();
      emit(projectId, "monitor.created", m.id, m);
      return clone(m);
    },
    async update(projectId, id, input) {
      await wait();
      const old = find(projectId, id);
      const n = normalize(input);
      const reset = old.kind !== n.kind || old.query !== n.query || old.url !== n.url;
      const now = new Date().toISOString();
      const m: Monitor = { ...n, id, projectId, createdBy: old.createdBy, createdAt: old.createdAt, updatedAt: now, state: old.state };
      if (!n.enabled) m.state = { ...(old.state ?? { value: 0, hasValue: false }), state: "paused", since: now, message: "Disabled." };
      else if (reset || old.state?.state === "paused") {
        const r = await check(projectId, n, false);
        m.state = { state: r.breach ? (n.forSeconds ? "pending" : "firing") : "ok", since: now, value: r.value, hasValue: r.hasValue, message: r.message, error: r.error, lastEval: now };
      }
      if (m.state?.state !== old.state?.state) record(m, { kind: "state", from: old.state?.state, to: m.state?.state, value: m.state?.value ?? 0, message: m.state?.message });
      st().monitors.splice(st().monitors.indexOf(old), 1, m);
      server.persist();
      emit(projectId, "monitor.updated", id, m);
      return clone(m);
    },
    async remove(projectId, id, confirm) {
      await wait();
      const m = find(projectId, id);
      if (confirm !== m.name) throw new ApiError(428, "Confirmation required", `Deleting monitor “${m.name}” and its alert history: pass ?confirm=${m.name} (the monitor name).`, "confirmation_required");
      st().monitors.splice(st().monitors.indexOf(m), 1);
      st().events = st().events.filter((e) => e.monitorId !== id);
      server.persist();
      emit(projectId, "monitor.deleted", id, { id });
    },
    async test(projectId, input) {
      await wait();
      return check(projectId, normalize(input), false);
    },
    async run(projectId, id) {
      await wait();
      const m = find(projectId, id);
      return check(projectId, m, m.state?.state === "firing" || m.state?.state === "resolving");
    },
    async ack(projectId, id, on) {
      await wait();
      const m = find(projectId, id);
      if (on && m.state?.state !== "firing" && m.state?.state !== "resolving") throw new ApiError(409, "Nothing to acknowledge", `“${m.name}” is ${m.state?.state ?? "ok"}, not firing. Acknowledge an alert while it fires; it ends when the alert resolves.`, "not_firing");
      record(m, { kind: on ? "ack" : "unack", value: m.state?.value ?? 0, actorId: server.state.user.id });
      return setState(m, on ? { ackBy: server.state.user.id, ackAt: new Date().toISOString() } : { ackBy: undefined, ackAt: undefined });
    },
    async silence(projectId, id, by) {
      await wait();
      const m = find(projectId, id);
      const until = by.until ? Date.parse(by.until) : Date.now() + (by.durationSeconds ?? 0) * 1000;
      if (!Number.isFinite(until) || until <= Date.now()) throw invalid("Silence until a time in the future, or pass durationSeconds above 0.");
      record(m, { kind: "silence", value: m.state?.value ?? 0, actorId: server.state.user.id, message: `Silenced until ${iso(until)}.` });
      return setState(m, { silencedUntil: iso(until), silencedBy: server.state.user.id });
    },
    async unsilence(projectId, id) {
      await wait();
      const m = find(projectId, id);
      record(m, { kind: "unsilence", value: m.state?.value ?? 0, actorId: server.state.user.id });
      return setState(m, { silencedUntil: undefined, silencedBy: undefined });
    },
    async history(projectId, id, q) {
      await wait();
      find(projectId, id);
      const all = st().events.filter((e) => e.monitorId === id);
      const off = Number(q.cursor) || 0;
      const lim = q.limit || 50;
      return { items: clone(all.slice(off, off + lim)), next: off + lim < all.length ? String(off + lim) : undefined };
    },
    async alerts(projectId, q) {
      await wait();
      const mine = new Set(st().monitors.filter((m) => m.projectId === projectId).map((m) => m.id));
      const all = st().events.filter((e) => mine.has(e.monitorId));
      const off = Number(q.cursor) || 0;
      const lim = q.limit || 50;
      return {
        active: clone(st().monitors.filter((m) => m.projectId === projectId && ["pending", "firing", "resolving"].includes(m.state?.state ?? ""))),
        history: clone(all.slice(off, off + lim)),
        next: off + lim < all.length ? String(off + lim) : undefined,
      };
    },
  };
}
