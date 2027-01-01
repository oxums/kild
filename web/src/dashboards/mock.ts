// The in-browser dashboards backend (?mock=1), faithful to
// core/monitors/dashboards.go and ops_monitors_dashboards.go: the generated
// built-ins (project overview, one per service), custom dashboards kept in
// the mock state, the same validation (grid fit, ranges, names) and live
// events on project.<id> for shared ones.
//
// Failure paths: writing a built-in answers 409 builtin; deleting without the
// exact name answers 428; a panel that sticks out of the grid answers 422.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import type { DashboardsApi } from "./api";
import type { Dashboard, DashboardInput, Panel } from "./types";

const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const RANGES = ["5m", "15m", "1h", "6h", "24h", "7d", "30d"];
const p = (o: Omit<Panel, "id"> & { id: string }): Panel => o;

export function builtinProject(projectId: string): Dashboard {
  return {
    id: "builtin-project", projectId, name: "Project overview", builtin: true, shared: true, range: "1h", refreshSeconds: 30,
    description: "CPU, memory, network, logs and traces of every service in this environment.",
    panels: [
      p({ id: "cpu", title: "CPU by service", kind: "line", signal: "metrics", query: "cpu", aggregate: "sum", groupBy: "service", unit: "cores", x: 0, y: 0, w: 6, h: 3 }),
      p({ id: "mem", title: "Memory by service", kind: "line", signal: "metrics", query: "memory", aggregate: "sum", groupBy: "service", unit: "bytes", x: 6, y: 0, w: 6, h: 3 }),
      p({ id: "rx", title: "Network in", kind: "area", signal: "metrics", query: "net_rx_bps", aggregate: "sum", groupBy: "service", unit: "bps", color: "green", x: 0, y: 3, w: 6, h: 3 }),
      p({ id: "tx", title: "Network out", kind: "area", signal: "metrics", query: "net_tx_bps", aggregate: "sum", groupBy: "service", unit: "bps", color: "orange", x: 6, y: 3, w: 6, h: 3 }),
      p({ id: "logs", title: "Log lines", kind: "bar", signal: "logs", query: "", unit: "count", x: 0, y: 6, w: 6, h: 3 }),
      p({ id: "errors", title: "Errors", kind: "bar", signal: "logs", query: "level>=error", unit: "count", color: "red", x: 6, y: 6, w: 6, h: 3 }),
      p({ id: "traces", title: "Recent traces", kind: "traces", signal: "traces", query: "", x: 0, y: 9, w: 12, h: 4 }),
    ],
  };
}

export function builtinService(projectId: string, serviceId: string, name: string, workflows = false): Dashboard {
  const q = (s: string) => `${s} service=${serviceId}`.trim();
  return {
    id: `builtin-service-${serviceId}`, projectId, serviceId, name, builtin: true, shared: true, range: "1h", refreshSeconds: 30,
    description: `Resources, logs and traces of ${name}.`,
    panels: [
      p({ id: "cpu", title: "CPU", kind: "line", signal: "metrics", query: q("cpu"), aggregate: "sum", groupBy: "replica", unit: "cores", color: "blue", x: 0, y: 0, w: 4, h: 3 }),
      p({ id: "mem", title: "Memory", kind: "line", signal: "metrics", query: q("memory"), aggregate: "sum", groupBy: "replica", unit: "bytes", color: "purple", x: 4, y: 0, w: 4, h: 3 }),
      p({ id: "memnow", title: "Memory now", kind: "stat", signal: "metrics", query: q("memory"), aggregate: "sum", unit: "bytes", color: "purple", x: 8, y: 0, w: 2, h: 3 }),
      p({ id: "oom", title: "Out-of-memory kills", kind: "stat", signal: "metrics", query: q("oom_kills"), aggregate: "sum", unit: "count", color: "red", x: 10, y: 0, w: 2, h: 3 }),
      p({ id: "rx", title: "Network in", kind: "area", signal: "metrics", query: q("net_rx_bps"), aggregate: "sum", unit: "bps", color: "green", x: 0, y: 3, w: 4, h: 3 }),
      p({ id: "tx", title: "Network out", kind: "area", signal: "metrics", query: q("net_tx_bps"), aggregate: "sum", unit: "bps", color: "orange", x: 4, y: 3, w: 4, h: 3 }),
      p({ id: "io", title: "Disk writes", kind: "area", signal: "metrics", query: q("io_write_bps"), aggregate: "sum", unit: "bps", color: "teal", x: 8, y: 3, w: 4, h: 3 }),
      p({ id: "logs", title: "Log lines", kind: "bar", signal: "logs", query: q(""), unit: "count", x: 0, y: 6, w: 6, h: 3 }),
      p({ id: "errors", title: "Errors", kind: "bar", signal: "logs", query: q("level>=error"), unit: "count", color: "red", x: 6, y: 6, w: 6, h: 3 }),
      p({ id: "recent", title: "Recent errors", kind: "logs", signal: "logs", query: q("level>=error"), x: 0, y: 9, w: 6, h: 4 }),
      p({ id: "traces", title: "Recent traces", kind: "traces", signal: "traces", query: q(""), x: 6, y: 9, w: 6, h: 4 }),
      ...(workflows
        ? [
            p({ id: "flows", title: "Workflows in progress", kind: "line", signal: "query", query: `running_workflows{service=${serviceId}} as "Running" & waiting_workflows{service=${serviceId}} as "Waiting" & sleeping_workflows{service=${serviceId}} as "Asleep"`, x: 0, y: 13, w: 6, h: 3 }),
            p({ id: "flowends", title: "Workflows that ended", kind: "bar", signal: "query", query: `succeeded_workflows{service=${serviceId}} as "Succeeded" & failed_workflows{service=${serviceId}} as "Failed"`, x: 6, y: 13, w: 6, h: 3 }),
          ]
        : []),
    ],
  };
}

const invalid = (detail: string) => new ApiError(422, "The dashboard isn't valid", detail, "invalid");

/** NormalizeDashboard: defaults, then the server's checks. */
export function normalize(d: DashboardInput): DashboardInput {
  const out = clone(d);
  out.name = (out.name ?? "").trim();
  if (!out.name) throw invalid("Name the dashboard.");
  out.range ||= "1h";
  if (!RANGES.includes(out.range)) throw invalid(`Range “${out.range}”: use 5m, 15m, 1h, 6h, 24h, 7d or 30d.`);
  out.panels ??= [];
  if (out.panels.length > 50) throw invalid(`${out.panels.length} panels; a dashboard holds at most 50 (setting dashboards.max_panels).`);
  const seen = new Set<string>();
  for (const pn of out.panels) {
    if (!pn.id || seen.has(pn.id)) pn.id = `pnl_${Math.random().toString(36).slice(2, 10)}`;
    seen.add(pn.id);
    pn.kind ||= "line";
    pn.signal ||= "metrics";
    const where = `Panel ${pn.title || pn.id}`;
    if (pn.signal === "metrics" && (!pn.query.trim() || pn.query.trim().split(/\s+/)[0]!.includes("="))) throw invalid(`${where}: a metrics query starts with the metric name, like: cpu service=…`);
    if (pn.signal === "metrics" && (pn.kind === "logs" || pn.kind === "traces")) throw invalid(`${where}: a ${pn.kind} panel needs signal ${pn.kind}.`);
    if (pn.kind === "traces" && pn.signal !== "traces" && pn.signal !== "query") throw invalid(`${where}: a traces panel needs signal traces.`);
    if ((pn.kind === "heatmap" || pn.kind === "histogram") && pn.signal !== "query") throw invalid(`${where}: a ${pn.kind} panel needs signal query.`);
    if (pn.signal === "query" && !pn.query.trim()) throw invalid(`${where}: query: write a query, like: http rollup count | rate`);
    if (pn.w <= 0) pn.w = 6;
    if (pn.h <= 0) pn.h = 3;
    if (pn.x < 0 || pn.y < 0 || pn.x + pn.w > 12 || pn.h > 12) throw invalid(`${where}: it must fit the 12-column grid (x+w ≤ 12, h ≤ 12).`);
  }
  return out;
}

let instance: DashboardsApi | null = null;
export function mockDashboards(): DashboardsApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockDashboards(server));
}

export function createMockDashboards(server: MockServer, opts: { latency?: number } = {}): DashboardsApi {
  const holder = server.state as typeof server.state & { dashboards?: Dashboard[] };
  const st = () => (holder.dashboards ??= []);
  const wait = () => sleep(opts.latency ?? 100 + Math.random() * 150);
  const emit = (projectId: string, kind: string, id: string, body: unknown) => server.publish(`project.${projectId}`, kind, id, { case: "json", value: jsonBytes(body) });
  const me = () => server.state.user.id;
  const builtins = (projectId: string) => {
    const out = [builtinProject(projectId)];
    const seen = new Set<string>();
    for (const e of server.state.environments.filter((x) => x.projectId === projectId))
      for (const r of (server.state.resources[e.id] ?? []) as Resource[])
        if (r.kind !== "volume" && r.kind !== "bucket" && !seen.has(r.name)) {
          seen.add(r.name);
          out.push(builtinService(projectId, r.id, r.name, !!r.config?.workflows));
        }
    return out;
  };
  const find = (projectId: string, id: string): Dashboard => {
    const d = id.startsWith("builtin-") ? builtins(projectId).find((x) => x.id === id) : st().find((x) => x.id === id && x.projectId === projectId && (x.shared || x.ownerId === me()));
    if (!d) throw new ApiError(404, "Dashboard not found", `No dashboard ${id} in this project. It may have been deleted, or it is private to someone else.`, "not_found");
    return d;
  };
  const builtinErr = () => new ApiError(409, "Built-in dashboards can't be changed", "Built-in dashboards are generated by Kild: duplicate one to change it.", "builtin");
  return {
    async list(projectId) {
      await wait();
      if (!server.state.projects.some((x) => x.id === projectId)) throw new ApiError(404, "Project not found", `No project ${projectId}.`, "not_found");
      const custom = st().filter((d) => d.projectId === projectId && (d.shared || d.ownerId === me())).sort((a, b) => a.name.localeCompare(b.name));
      return clone([...builtins(projectId), ...custom].map((d) => ({ ...d, panels: [] })));
    },
    async get(projectId, id) {
      await wait();
      return clone(find(projectId, id));
    },
    async create(projectId, input) {
      await wait();
      const n = normalize(input);
      if (st().filter((d) => d.projectId === projectId).length >= 100) throw invalid("This project already has 100 dashboards, the limit (setting dashboards.max_per_project).");
      const now = new Date().toISOString();
      const d: Dashboard = { ...n, id: `dash_${Math.random().toString(36).slice(2, 12)}`, projectId, ownerId: me(), shared: !!n.shared, panels: n.panels, createdAt: now, updatedAt: now };
      st().push(d);
      server.persist();
      if (d.shared) emit(projectId, "dashboard.created", d.id, d);
      return clone(d);
    },
    async update(projectId, id, input) {
      await wait();
      if (id.startsWith("builtin-")) throw builtinErr();
      const old = find(projectId, id);
      const n = normalize(input);
      const d: Dashboard = { ...old, ...n, shared: !!n.shared, panels: n.panels, id, projectId, ownerId: old.ownerId, builtin: false, updatedAt: new Date().toISOString() };
      st().splice(st().indexOf(old), 1, d);
      server.persist();
      if (d.shared) emit(projectId, "dashboard.updated", id, d);
      else if (old.shared) emit(projectId, "dashboard.deleted", id, { id });
      return clone(d);
    },
    async remove(projectId, id, confirm) {
      await wait();
      if (id.startsWith("builtin-")) throw builtinErr();
      const d = find(projectId, id);
      if (confirm !== d.name) throw new ApiError(428, "Confirmation required", `Deleting dashboard “${d.name}”: pass ?confirm=${d.name} (the dashboard name).`, "confirmation_required");
      st().splice(st().indexOf(d), 1);
      server.persist();
      if (d.shared) emit(projectId, "dashboard.deleted", id, { id });
    },
    async duplicate(projectId, id, o) {
      const src = find(projectId, id);
      return this.create(projectId, { name: o.name?.trim() || `${src.name} copy`, description: src.description, shared: !!o.shared, serviceId: src.serviceId, range: src.range, refreshSeconds: src.refreshSeconds, panels: clone(src.panels) });
    },
  };
}
