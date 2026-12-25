// The in-browser errors backend (?mock=1), faithful to core/issues: the same
// states, limits, errors (what/why/fix) and live events. The first project has
// errors in several languages, its other one none. What only core/issues knows
// (how traces are told apart) is made up: "These are different" makes one new
// error of a third of the occurrences.
import { ApiError } from "@/api/api";
import { jsonBytes, parseJsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { mergeDefs } from "@/settings/store";
import type { ResolvedSetting } from "@/settings/types";
import type { IssueQuery, IssuesApi } from "./api";
import type { IssueChange, IssueDeployment, IssueEvent, IssueFrame, IssueHealth, IssueHint, IssueTrace, IssueView } from "./types";

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const PAGE = 50; // issues.page.size
const CHART = 14 * 24; // issues.chart.range, in hours
const KEEP = 50; // issues.events.keep

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = (t: number) => new Date(t).toISOString();

/** One error: what is stored, and what names, deployments and the last day come from. */
interface Row extends Omit<IssueView, "serviceName" | "environmentName" | "assignee" | "firstIn" | "lastIn" | "resolvedIn" | "returnedIn" | "day" | "canEdit"> {
  assigneeId?: string;
  first?: string;
  last?: string;
  resolved?: string;
  returned?: string;
  /** Per hour, the newest last. */
  hours: number[];
  trace?: IssueTrace;
  text: string;
  mixed?: boolean;
  traceId?: string;
  hint?: IssueHint;
  /** How many of its occurrences were in each deployment. */
  deps: Record<string, number>;
}

const app = (fn: string, file: string, line: number, text: string): IssueFrame => ({ function: fn, file, line, app: true, text });
const lib = (fn: string, file: string, line: number, text: string): IssueFrame => ({ function: fn, file, line, app: false, text });
const js = (own: boolean, fn: string, file: string, line: number) => (own ? app : lib)(fn, file, line, `    at ${fn} (${file}:${line}:14)`);
const printed = (t: IssueTrace) => t.exceptions.map((e, k) => [(k ? "Caused by: " : "") + [e.type, e.message].filter(Boolean).join(": "), ...e.frames.map((f) => f.text)].join("\n")).join("\n");

const NODE: IssueTrace = {
  language: "javascript",
  cause: 0,
  exceptions: [
    {
      type: "TypeError",
      message: "Cannot read properties of undefined (reading 'shippingAddress')",
      frames: [
        js(true, "formatAddress", "src/checkout/address.ts", 42),
        js(true, "CheckoutSummary.render", "src/checkout/components/summary/CheckoutSummaryWithDiscountsAndGiftCards.tsx", 118),
        js(false, "Layer.handle", "node_modules/express/lib/router/layer.js", 95),
        js(false, "next", "node_modules/express/lib/router/route.js", 149),
        js(false, "Route.dispatch", "node_modules/express/lib/router/route.js", 119),
        js(false, "Layer.handle", "node_modules/express/lib/router/layer.js", 95),
        js(false, "Function.process_params", "node_modules/express/lib/router/index.js", 346),
        js(false, "next", "node_modules/express/lib/router/index.js", 280),
        js(true, "withSession", "src/server/middleware/session.ts", 27),
        js(false, "process.processTicksAndRejections", "node:internal/process/task_queues", 105),
      ],
    },
  ],
};
const JAVA: IssueTrace = {
  language: "java",
  cause: 1,
  exceptions: [
    {
      type: "org.springframework.dao.DataAccessResourceFailureException",
      message: "Unable to acquire JDBC Connection for tenant 'acme-europe-west' [HikariPool-1 - Connection is not available, request timed out after 30000ms.]",
      frames: [
        lib("org.springframework.orm.jpa.vendor.HibernateJpaDialect.convertHibernateAccessException", "HibernateJpaDialect.java", 277, "\tat org.springframework.orm.jpa.vendor.HibernateJpaDialect.convertHibernateAccessException(HibernateJpaDialect.java:277)"),
        lib("org.springframework.orm.jpa.JpaTransactionManager.doBegin", "JpaTransactionManager.java", 466, "\tat org.springframework.orm.jpa.JpaTransactionManager.doBegin(JpaTransactionManager.java:466)"),
        app("com.acme.billing.invoices.InvoiceReconciliationScheduledService.reconcileOutstandingInvoicesForTenant", "InvoiceReconciliationScheduledService.java", 88, "\tat com.acme.billing.invoices.InvoiceReconciliationScheduledService.reconcileOutstandingInvoicesForTenant(InvoiceReconciliationScheduledService.java:88)"),
      ],
    },
    {
      type: "java.sql.SQLTransientConnectionException",
      message: "HikariPool-1 - Connection is not available, request timed out after 30000ms.",
      frames: [
        lib("com.zaxxer.hikari.pool.HikariPool.createTimeoutException", "HikariPool.java", 696, "\tat com.zaxxer.hikari.pool.HikariPool.createTimeoutException(HikariPool.java:696)"),
        lib("com.zaxxer.hikari.pool.HikariPool.getConnection", "HikariPool.java", 181, "\tat com.zaxxer.hikari.pool.HikariPool.getConnection(HikariPool.java:181)"),
        app("com.acme.billing.db.TenantDataSource.getConnection", "TenantDataSource.java", 51, "\tat com.acme.billing.db.TenantDataSource.getConnection(TenantDataSource.java:51)"),
      ],
    },
  ],
};
const PYTHON: IssueTrace = {
  language: "python",
  cause: 0,
  exceptions: [
    {
      type: "redis.exceptions.ConnectionError",
      message: "Error 111 connecting to redis:6379. Connection refused.",
      frames: [
        app("main", "/app/worker/__main__.py", 31, '  File "/app/worker/__main__.py", line 31, in main'),
        app("take", "/app/worker/queue.py", 77, '  File "/app/worker/queue.py", line 77, in take'),
        lib("execute_command", "/usr/local/lib/python3.13/site-packages/redis/client.py", 559, '  File "/usr/local/lib/python3.13/site-packages/redis/client.py", line 559, in execute_command'),
        lib("get_connection", "/usr/local/lib/python3.13/site-packages/redis/connection.py", 1109, '  File "/usr/local/lib/python3.13/site-packages/redis/connection.py", line 1109, in get_connection'),
        lib("connect", "/usr/local/lib/python3.13/site-packages/redis/connection.py", 283, '  File "/usr/local/lib/python3.13/site-packages/redis/connection.py", line 283, in connect'),
      ],
    },
  ],
};
const GO: IssueTrace = {
  language: "go",
  cause: 0,
  exceptions: [
    {
      type: "panic",
      message: "runtime error: index out of range [4] with length 4",
      frames: [
        app("main.(*Shard).At", "/src/shard.go", 63, "main.(*Shard).At(...)\n\t/src/shard.go:63"),
        app("main.rebalance", "/src/rebalance.go", 129, "main.rebalance({0xc0001a4000, 0x4, 0x4})\n\t/src/rebalance.go:129 +0x1d4"),
        lib("runtime.goexit", "/usr/local/go/src/runtime/asm_amd64.s", 1700, "runtime.goexit({})\n\t/usr/local/go/src/runtime/asm_amd64.s:1700 +0x1"),
      ],
    },
  ],
};
const simple = (language: string, type: string, message: string, frames: IssueFrame[]): IssueTrace => ({ language, cause: 0, exceptions: [{ type, message, frames }] });
const REDIS_HINT: IssueHint = {
  code: "connection_refused",
  title: "Nothing answers at redis:6379",
  why: "The name was found, but no process listens on that port. The service is stopped, still starting, or listens on another port.",
  steps: [{ text: "See whether it runs:", command: "kild logs redis" }, { text: "Wait for it in the start command, or connect again after a pause." }],
};

const notFound = () => new ApiError(404, "Error not found", "It was deleted, merged into another one, or not seen for longer than issues.retention. Or you may not read the logs of its environment. Reload the list.", "issue_not_found");
const unprocessable = (title: string, detail: string, code: string) => new ApiError(422, title, detail, code);

const FULL =
  "This project's file of errors is full, so new ones are not counted. The logs themselves are not affected. Delete errors you do not need, keep them for less time (issues.retention), or raise projdb.file.max_bytes. If the disk itself is full, free space on the server.";

let instance: IssuesApi | null = null;
/** ?errors= shows what the made-up data does not come to by itself: full, skipped, off, many and fail, with commas between. */
export function mockIssues(): IssuesApi {
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance ??= createMockIssues(server, { show: new URLSearchParams(location.search).get("errors") ?? "" }));
}

export function createMockIssues(server: MockServer, { latency = 160, show = "" }: { latency?: number; show?: string } = {}): IssuesApi {
  const start = Date.now();
  const shows = new Set(show.split(","));
  const def = { kind: "bool" as const, default: true, group: "Errors", client: false };
  // The dashboard's own settings do not include them, and the mock saves only settings it knows.
  mergeDefs([
    { ...def, key: "issues.enabled", title: "Group errors", description: "Find stack traces and errors in the logs.", scopes: ["instance"] },
    { ...def, key: "issues.project", title: "Group errors of this project", description: "Off for a project or an environment: its errors are not grouped.", scopes: ["workspace", "project", "environment"] },
  ]);
  let seq = 0;
  const id = () => `iss_mock${(++seq).toString(36).padStart(4, "0")}`;

  const spread = (total: number, ageH: number, idleH: number, peak = 0.5): number[] => {
    // Always the same picture: a slow wave with its peak at `peak` of the time it was seen in.
    const from = CHART - Math.min(CHART, Math.max(1, ageH));
    const until = CHART - idleH;
    const w = Array.from({ length: CHART }, (_, i) => (i < from || i >= until ? 0 : (1 + Math.sin(i * 1.7) * 0.6) * Math.exp(-(((i - from) / Math.max(1, until - from) - peak) ** 2) * 5)));
    const sum = w.reduce((a, b) => a + b, 0) || 1;
    // What rounding leaves goes on to the next hour, so the bars add up to the count.
    let rest = 0;
    return w.map((x) => {
      rest += (x / sum) * total;
      const n = Math.floor(rest + 1e-6);
      rest -= n;
      return n;
    });
  };
  const make = (p: Partial<Row> & Pick<Row, "serviceId" | "environmentId" | "message" | "count">, age: number, idle: number, peak?: number): Row => {
    const hours = p.hours ?? spread(p.count, age / H, Math.floor(idle / H), peak);
    return {
      id: id(),
      rules: 1,
      status: "open",
      firstSeen: iso(start - age),
      lastSeen: iso(start - idle),
      text: p.trace ? printed(p.trace) : p.message,
      language: p.trace?.language,
      type: p.trace?.exceptions[p.trace.cause]!.type,
      deps: p.last ? { [p.last]: p.count } : {},
      ...p,
      hours,
    };
  };
  const web = { serviceId: "res_web", environmentId: "env_prod" };
  const api = { serviceId: "res_api", environmentId: "env_staging" };
  const worker = { serviceId: "res_worker", environmentId: "env_staging" };

  const list: Row[] = [
    make({ ...web, trace: NODE, message: NODE.exceptions[0]!.message!, function: "formatAddress", file: "src/checkout/address.ts", line: 42, count: 128, first: "dep_web_5", last: "dep_web_5", traceId: "4bf92f3577b34da6a3ce929d0e0e4736" }, 1.9 * H, 2 * MIN),
    make({ ...web, trace: simple("javascript", "RangeError", "Invalid time value", [js(true, "formatDeliveryWindow", "src/checkout/delivery.ts", 17), js(false, "Array.map", "node:internal/array", 1)]), message: "Invalid time value", function: "formatDeliveryWindow", file: "src/checkout/delivery.ts", line: 17, count: 7, first: "dep_web_3", last: "dep_web_5", returned: "dep_web_5", returnedAt: iso(start - 70 * MIN), assigneeId: "usr_grace", deps: { dep_web_3: 4, dep_web_5: 3 } }, 3 * D, 22 * MIN, 0.9),
    make({ ...api, trace: JAVA, message: "HikariPool-1 - Connection is not available, request timed out after 30000ms.", function: "com.acme.billing.db.TenantDataSource.getConnection", file: "TenantDataSource.java", line: 51, count: 128_431, first: "dep_api_1", last: "dep_api_2", assigneeId: "usr_ada", deps: { dep_api_1: 98_000, dep_api_2: 30_431 } }, 9 * D, 6 * MIN, 0.7),
    make({ ...worker, trace: PYTHON, message: PYTHON.exceptions[0]!.message!, function: "take", file: "/app/worker/queue.py", line: 77, count: 2_310, first: "dep_worker_1", last: "dep_worker_2", hint: REDIS_HINT, deps: { dep_worker_1: 12, dep_worker_2: 2_298 } }, 2 * D, 26 * MIN, 0.95),
    make({ ...worker, trace: GO, mixed: true, message: GO.exceptions[0]!.message!, function: "main.(*Shard).At", file: "/src/shard.go", line: 63, count: 3, first: "dep_worker_2", last: "dep_worker_2", text: `${GO.exceptions[0]!.type}: ${GO.exceptions[0]!.message}\n\ngoroutine 1 [running]:\nmain.(*Shard).At(...)\npanic: assignment to entry in nil map\n\t/src/shard.go:63\nmain.(*Index).Put(0x0, {0xc000012345, 0x9})\nmain.rebalance({0xc0001a4000, 0x4, 0x4})\n\t/src/index.go:20 +0x2c\n\t/src/rebalance.go:129 +0x1d4` }, 30 * MIN, 27 * MIN),
    make({ ...api, other: true, message: "Other errors, too many kinds to list", count: 4_812, first: "dep_api_2", last: "dep_api_2", text: "import of /data/uploads/2026/customer-8841-Müller & Söhne.csv failed: unexpected column 17" }, 26 * H, 9 * MIN, 0.8),
    make({ ...web, message: "upstream payments.internal answered 502 for POST /v2/charges/ch_3QxYtUnbrokenIdentifierThatIsVeryLongAndHasNoSpacesAtAllSoItCannotWrapAnywhere_0123456789abcdef0123456789abcdef", count: 41, first: "dep_web_3", last: "dep_web_5", deps: { dep_web_3: 30, dep_web_5: 11 } }, 2.5 * D, 55 * MIN),
    make({ ...web, trace: simple("ruby", "ActiveRecord::RecordNotUnique", 'PG::UniqueViolation: ERROR: duplicate key value violates unique constraint "index_orders_on_number"', [app("create", "app/services/orders/create.rb", 24, "app/services/orders/create.rb:24:in 'create'"), lib("save!", "/usr/local/bundle/gems/activerecord-8.0.1/lib/active_record/persistence.rb", 405, "/usr/local/bundle/gems/activerecord-8.0.1/lib/active_record/persistence.rb:405:in 'save!'")]), message: 'PG::UniqueViolation: ERROR: duplicate key value violates unique constraint "index_orders_on_number"', function: "create", file: "app/services/orders/create.rb", line: 24, count: 16, first: "dep_web_3", last: "dep_web_3", status: "resolved", resolved: "dep_web_3", resolvedAt: iso(start - 2.5 * H) }, 3 * D, 90 * MIN, 0.6),
    make({ ...worker, trace: simple("php", "Symfony\\Component\\Mailer\\Exception\\TransportException", 'Connection could not be established with host "smtp.example.com:587"', [app("App\\Mail\\Digest->send", "/app/src/Mail/Digest.php", 58, "#0 /app/src/Mail/Digest.php(58): App\\Mail\\Digest->send()")]), message: 'Connection could not be established with host "smtp.example.com:587"', function: "App\\Mail\\Digest->send", file: "/app/src/Mail/Digest.php", line: 58, count: 92, first: "dep_worker_1", last: "dep_worker_1", status: "resolved", resolved: "dep_worker_1", resolvedAt: iso(start - 20 * H) }, 6 * D, 30 * H),
    make({ ...api, trace: simple("dotnet", "System.OperationCanceledException", "The operation was canceled.", [app("Acme.Export.CsvWriter.FlushAsync", "/src/Export/CsvWriter.cs", 91, "   at Acme.Export.CsvWriter.FlushAsync() in /src/Export/CsvWriter.cs:line 91")]), message: "The operation was canceled.", function: "Acme.Export.CsvWriter.FlushAsync", file: "/src/Export/CsvWriter.cs", line: 91, count: 640, first: "dep_api_1", last: "dep_api_2", status: "ignored", ignoreUntil: iso(start + 21 * H) }, 8 * D, 25 * MIN),
    make({ ...web, trace: simple("rust", "panicked", "called `Option::unwrap()` on a `None` value", [app("thumbs::resize", "src/resize.rs", 40, "   3: thumbs::resize\n             at ./src/resize.rs:40:18")]), message: "called `Option::unwrap()` on a `None` value", function: "thumbs::resize", file: "src/resize.rs", line: 40, count: 58, first: "dep_web_1", last: "dep_web_5", status: "ignored", ignoreLeft: 87 }, 12 * D, 5 * H),
  ];

  if (shows.has("many"))
    for (let n = 1; n <= 130; n++) {
      const file = `src/jobs/import/step${n}.ts`;
      const message = `Row ${n * 37} of the nightly import has no price`;
      list.push(make({ ...web, trace: simple("javascript", "ImportError", message, [js(true, "readRow", file, n)]), message, function: "readRow", file, line: n, count: n * 3, first: "dep_web_3", last: "dep_web_5" }, 3 * D, n * 9 * MIN));
    }

  // ---- settings: the mock drops the scope of a write, which only its event still has
  const switched = new Map<string, boolean>(shows.has("off") ? server.state.projects.map((p) => [p.id, false]) : []);
  const publish = server.publish.bind(server);
  server.publish = (topic, kind, key, payload, logged) => {
    if (kind === "config.changed" && key.startsWith("issues.") && payload?.case === "json" && payload.value) {
      const r = parseJsonBytes<ResolvedSetting>(payload.value);
      switched.set(key === "issues.enabled" ? key : (r.ref?.id ?? ""), r.source === "default" || r.value === true);
    }
    return publish(topic, kind, key, payload, logged);
  };
  const projectOf = (envId: string) => server.state.environments.find((e) => e.id === envId)?.projectId;
  const health = (projectId: string, envId?: string): IssueHealth => {
    if (switched.get("issues.enabled") === false) return { enabled: false, offBy: "issues.enabled", dropped: 0 };
    const on = (envId && switched.get(envId)) ?? switched.get(projectId) ?? true;
    const more = { dropped: shows.has("skipped") ? 48_213 : 0, problem: shows.has("full") ? { at: iso(start - 4 * MIN), reason: FULL } : undefined };
    return on ? { enabled: true, ...more } : { enabled: false, offBy: "issues.project", ...more };
  };

  // ---- views
  const depOf = (depId: string | undefined, count = 0): IssueDeployment | undefined => {
    const d = server.state.deployments.find((x) => x.id === depId);
    return d && { id: d.id, title: d.title, commitSha: d.commitSha, state: d.state, createdAt: d.createdAt, count };
  };
  const people = [
    { id: "usr_ada", name: "Ada Lovelace" },
    { id: "usr_grace", name: "Grace Hopper" },
  ];
  const me = () => server.state.user.id;
  const view = (r: Row): IssueView => {
    const { hours, trace: _t, text: _x, mixed: _m, traceId: _i, hint: _h, deps: _d, assigneeId, first, last, resolved, returned, ...rest } = r;
    const env = server.state.environments.find((e) => e.id === r.environmentId);
    return clone({
      ...rest,
      serviceName: server.state.resources[r.environmentId]?.find((x) => x.id === r.serviceId)?.name ?? r.serviceId,
      environmentName: env?.name ?? r.environmentId,
      assignee: people.find((p) => p.id === assigneeId),
      firstIn: depOf(first),
      lastIn: depOf(last),
      resolvedIn: depOf(resolved),
      returnedIn: depOf(returned),
      day: hours.slice(-24),
      canEdit: true,
    });
  };
  const mine = (projectId: string) => list.filter((r) => projectOf(r.environmentId) === projectId);
  const find = (projectId: string, ids: string[]) =>
    ids.map((x) => {
      const r = mine(projectId).find((y) => y.id === x);
      if (!r) throw notFound();
      return r;
    });
  const changed = (projectId: string, ids: string[]) => void server.publish(`project.${projectId}.issues`, "issues.changed", projectId, { case: "json", value: jsonBytes({ ids }) }, false);
  const latest = (r: Row, n = 0): IssueEvent => {
    // The kept ones, evenly spread over its last day.
    const at = Date.parse(r.lastSeen) - (n * Math.min(D, Date.parse(r.lastSeen) - Date.parse(r.firstSeen))) / Math.min(KEEP, r.count);
    return {
      id: String(100_000 - n),
      at: iso(at),
      deployment: depOf(r.last),
      replica: `${r.serviceId.replace("res_", "")}-${(n % 3) + 1}`,
      stream: "stderr",
      seq: 40_000 - n * 37,
      traceId: r.traceId && n % 2 === 0 ? r.traceId : undefined,
      mixed: r.mixed && n === 0 ? true : undefined,
      text: r.text,
    };
  };

  function apply(r: Row, c: IssueChange) {
    if (c.assignee !== undefined) {
      const who = c.assignee === "me" ? me() : c.assignee;
      if (who && !people.some((p) => p.id === who)) throw unprocessable("Cannot be assigned", `${who} may not see this project. Add them as a member first.`, "not_a_member");
      r.assigneeId = who || undefined;
    }
    if (c.ignoreUntil && Date.parse(c.ignoreUntil) <= Date.now()) throw unprocessable("That time has passed", "ignoreUntil must be in the future.", "until_is_past");
    if (!c.status) return;
    r.status = c.status;
    r.resolved = r.resolvedAt = r.ignoreUntil = r.ignoreLeft = undefined;
    if (c.status === "resolved") {
      r.resolvedAt = iso(Date.now());
      r.resolved = depOf(c.resolvedIn)?.id ?? r.last;
    }
    if (c.status === "ignored") {
      r.ignoreUntil = c.ignoreUntil;
      r.ignoreLeft = c.ignoreCount || undefined;
    }
  }

  const matches = (r: Row, q: IssueQuery) =>
    (!q.environment || r.environmentId === q.environment) &&
    (!q.service || r.serviceId === q.service) &&
    (!q.deployment || !!r.deps[q.deployment]) &&
    (!q.q || [r.type, r.message, r.function, r.file].some((s) => s?.toLowerCase().includes(q.q!.toLowerCase())));

  const wait = async <T>(f: () => T): Promise<T> => {
    if (latency) await sleep(latency);
    if (shows.has("fail")) throw new ApiError(507, "The file of errors was damaged", "the file is not a database. Kild moves it aside and starts a new one: try again.", "issues_storage_damaged");
    return clone(f());
  };

  return {
    list: (projectId, q) =>
      wait(() => {
        const all = mine(projectId).filter((r) => matches(r, q));
        const of = (s: string) => all.filter((r) => r.status === s).length;
        const items = all.filter((r) => !q.status || q.status === "all" || r.status === q.status).sort((a, b) => (q.sort === "count" ? b.count - a.count : Date.parse(b.lastSeen) - Date.parse(a.lastSeen)));
        const from = Number(q.after ?? 0);
        return { items: items.slice(from, from + PAGE).map(view), next: items.length > from + PAGE ? String(from + PAGE) : undefined, counts: { open: of("open"), resolved: of("resolved"), ignored: of("ignored") }, ...health(projectId, q.environment) };
      }),
    get: (projectId, x) =>
      wait(() => {
        const [r] = find(projectId, [x]) as [Row];
        const from = Math.floor(Date.now() / H) * H - (CHART - 1) * H;
        const deployments = server.state.deployments.filter((d) => d.resourceId === r.serviceId && (r.deps[d.id] || Date.parse(d.createdAt) >= from)).map((d) => depOf(d.id, r.deps[d.id] ?? 0)!);
        return { ...view(r), trace: r.trace, latest: latest(r), hint: r.hint, chart: { from: iso(from), stepMs: H, counts: r.hours }, deployments };
      }),
    events: (projectId, x, after) =>
      wait(() => {
        const [r] = find(projectId, [x]) as [Row];
        const from = Number(after ?? 0);
        const kept = Math.min(KEEP, r.count);
        const until = Math.min(kept, from + 20);
        return { items: Array.from({ length: until - from }, (_, k) => latest(r, from + k)), next: until < kept ? String(until) : undefined };
      }),
    change: (projectId, ids, c) =>
      wait(() => {
        const rows = find(projectId, ids);
        for (const r of rows) apply(r, c);
        changed(projectId, ids);
        return rows.map(view);
      }),
    remove: (projectId, ids) =>
      wait(() => {
        for (const r of find(projectId, ids)) list.splice(list.indexOf(r), 1);
        changed(projectId, ids);
      }),
    merge: (projectId, x, from) =>
      wait(() => {
        const [into, ...rest] = find(projectId, [x, ...from]) as [Row, ...Row[]];
        if (rest.some((r) => r.serviceId !== into.serviceId)) throw new ApiError(409, "Not of one service", "Only errors of the same service can be merged. Select those of one service.", "other_service");
        for (const r of rest) {
          into.count += r.count;
          into.hours = into.hours.map((n, k) => n + r.hours[k]!);
          for (const [d, n] of Object.entries(r.deps)) into.deps[d] = (into.deps[d] ?? 0) + n;
          if (r.firstSeen < into.firstSeen) [into.firstSeen, into.first] = [r.firstSeen, r.first];
          if (r.lastSeen > into.lastSeen) [into.lastSeen, into.last] = [r.lastSeen, r.last];
          list.splice(list.indexOf(r), 1);
        }
        changed(projectId, [x, ...from]);
        return view(into);
      }),
    split: (projectId, x) =>
      wait(() => {
        const [r] = find(projectId, [x]) as [Row];
        const third = Math.floor(r.count / 3);
        if (r.other || !r.trace || !third) throw new ApiError(409, "These cannot be told apart", "Nothing in these occurrences tells them apart any more: their stack traces are the same, and their messages but for numbers, ids and quoted text. A more telling message or an error type of its own in the code would do it.", "nothing_to_split");
        const more = { ...clone(r), id: id(), count: third, hours: r.hours.map((n) => Math.floor(n / 3)), function: "applyDiscount", line: 12 };
        r.count -= third;
        r.hours = r.hours.map((n, k) => n - more.hours[k]!);
        list.push(more);
        changed(projectId, [r.id, more.id]);
        return view(r);
      }),
    ofDeployment: (depId) =>
      wait(() => {
        const d = server.state.deployments.find((y) => y.id === depId);
        if (!d) throw new ApiError(404, "Not found", `no deployment ${depId}`, "not_found");
        const projectId = projectOf(d.environmentId) ?? "";
        const isNew = (r: Row) => r.first === depId || r.returned === depId;
        const items = list.filter(isNew).sort((a, b) => b.count - a.count);
        return { items: items.map(view), known: list.filter((r) => !isNew(r) && r.deps[depId]).length, since: (d.state !== "failed" && d.finishedAt) || d.createdAt, ...health(projectId, d.environmentId) };
      }),
  };
}
