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
import { TEST_TYPE } from "./sdk";
import type { IssueChange, IssueDeployment, IssueEvent, IssueFrame, IssueHealth, IssueHint, IssueKeyView, IssueReport, IssueTrace, IssueView, SourceMapsView } from "./types";

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const PAGE = 50; // issues.page.size
const CHART = 14 * 24; // issues.chart.range, in hours
const KEEP = 50; // issues.events.keep

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => (v === undefined ? v : (JSON.parse(JSON.stringify(v)) as T));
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
  /** What an SDK sent with it. `at` of its steps: milliseconds before. */
  report?: Omit<IssueReport, "trace">;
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
/** A frame of a built script that a source map turned back. */
const mapped = (fn: string, file: string, line: number, codeLine: number, code: string[], built: string): IssueFrame => ({ function: fn, file, line, column: 9, app: true, code, codeLine, built, text: `at ${fn} (${file}:${line}:9)` });
const BROWSER: IssueTrace = {
  language: "javascript",
  cause: 0,
  exceptions: [
    {
      type: "TypeError",
      message: "Cannot read properties of undefined (reading 'amount')",
      frames: [
        mapped("totalOf", "src/cart/total.ts", 6, 3, ["export function totalOf(items: Item[]): number {", "  let sum = 0;", "  for (const item of items) {", "    sum += item.price!.amount; // the one that has no price throws", "  }", "  return sum;", "}"], "/assets/index-CTMaL58O.js:1:48210"),
        mapped("Checkout", "src/checkout/Checkout.tsx", 41, 38, ["export function Checkout({ cart }: { cart: Cart }) {", "  const { currency } = useShop();", "  const total = useMemo(", "    () => format(totalOf(cart.items), currency, { locale: navigator.language, minimumFractionDigits: 2 }),", "    [cart.items, currency],", "  );"], "/assets/index-CTMaL58O.js:1:51877"),
        { function: "renderWithHooks", file: "node_modules/react-dom/cjs/react-dom-client.production.js", line: 4031, column: 18, app: false, library: true, built: "/assets/vendor-8f1c02d4.js:9:70112", text: "at renderWithHooks (node_modules/react-dom/cjs/react-dom-client.production.js:4031:18)" },
        { function: "beginWork", file: "node_modules/react-dom/cjs/react-dom-client.production.js", line: 6102, column: 12, app: false, library: true, built: "/assets/vendor-8f1c02d4.js:9:81240", text: "at beginWork (node_modules/react-dom/cjs/react-dom-client.production.js:6102:12)" },
      ],
    },
  ],
};
const BUILT: IssueTrace = {
  language: "javascript",
  cause: 0,
  exceptions: [
    {
      type: "ChunkLoadError",
      message: "Loading chunk 4821 failed.",
      frames: [
        { function: "r.f.j", file: "https://shop.example.com/assets/runtime-91ab3c.js", line: 1, column: 2210, app: true, noMap: "missing", text: "at r.f.j (https://shop.example.com/assets/runtime-91ab3c.js:1:2210)" },
        { function: "Promise.all", file: "https://shop.example.com/assets/index-CTMaL58O.js", line: 1, column: 913, app: true, noMap: "missing", text: "at Promise.all (https://shop.example.com/assets/index-CTMaL58O.js:1:913)" },
      ],
    },
  ],
};
const ago = (ms: number) => String(ms); // turned into a time next to the occurrence it is of
const CHROME: Omit<IssueReport, "trace"> = {
  fromBrowser: true,
  browser: "Chrome 142",
  os: "Windows",
  country: "DE",
  page: "https://shop.example.com/checkout",
  release: "shop@4f1c2ab",
  environment: "production",
  level: "error",
  sdk: "sentry.javascript.react 11.29.0",
  tags: [
    { key: "cart.items", value: "3" },
    { key: "experiment", value: "new-checkout" },
    { key: "note", value: "<img src=x onerror=alert(1)> [click](https://evil.example)" },
  ],
  breadcrumbs: [
    { at: ago(94_000), category: "navigation", from: "/", to: "/shoes" },
    { at: ago(71_300), category: "fetch", method: "GET", url: "/api/products", status: "200" },
    { at: ago(52_000), category: "ui.click", message: "main > ul.grid > li > button.add-to-cart" },
    { at: ago(51_800), category: "fetch", method: "POST", url: "/api/cart", status: "201" },
    { at: ago(20_400), category: "navigation", from: "/shoes", to: "/cart" },
    { at: ago(8_900), category: "console", level: "warning", message: "Price of cup is missing, showing none" },
    { at: ago(3_200), category: "ui.click", message: "form#pay > button[type=submit]" },
    { at: ago(3_000), category: "navigation", from: "/cart", to: "/checkout" },
    { at: ago(240), category: "fetch", method: "GET", url: "/api/prices", status: "502" },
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
/** ?errors= shows what the made-up data does not come to by itself: full, skipped, off, many, fail, noaddress and blocked, with commas between. */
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

  list.push(
    make({ ...web, kind: "sdk", trace: BROWSER, report: CHROME, message: BROWSER.exceptions[0]!.message!, function: "totalOf", file: "src/cart/total.ts", line: 6, count: 64, first: "dep_web_5", last: "dep_web_5" }, 5 * H, 4 * MIN),
    make({ ...web, kind: "sdk", trace: BUILT, report: { ...CHROME, browser: "Safari 26", os: "iOS", country: "IT", page: "https://shop.example.com/shoes/7", tags: [], breadcrumbs: CHROME.breadcrumbs.slice(0, 2) }, message: BUILT.exceptions[0]!.message!, function: "r.f.j", file: "https://shop.example.com/assets/runtime-91ab3c.js", line: 1, count: 9, first: "dep_web_3", last: "dep_web_3" }, 2 * D, 3 * H),
    make({ ...web, kind: "noise", message: "Errors of browser extensions and of scripts from other sites", text: "Error: Extension context invalidated.\n    at chrome-extension://abcdefgh/content.js:2:811", count: 412, last: "dep_web_5", status: "ignored" }, 12 * D, 11 * MIN),
  );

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
    const { hours, trace: _t, text: _x, mixed: _m, traceId: _i, hint: _h, deps: _d, report: _r, assigneeId, first, last, resolved, returned, ...rest } = r;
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
      replica: r.kind ? undefined : `${r.serviceId.replace("res_", "")}-${(n % 3) + 1}`,
      stream: r.kind ? "sdk" : "stderr",
      seq: 40_000 - n * 37,
      report: r.report && r.trace && { ...r.report, trace: r.trace, breadcrumbs: r.report.breadcrumbs.map((b) => ({ ...b, at: iso(at - Number(b.at)) })) },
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
    (!q.kind || (r.kind ?? "log") === q.kind) &&
    (!q.q || [r.type, r.message, r.function, r.file].some((s) => s?.toLowerCase().includes(q.q!.toLowerCase())));

  const wait = async <T>(f: () => T): Promise<T> => {
    if (latency) await sleep(latency);
    if (shows.has("fail")) throw new ApiError(507, "The file of errors was damaged", "the file is not a database. Kild moves it aside and starts a new one: try again.", "issues_storage_damaged");
    return clone(f());
  };

  // ---- errors from SDKs: the first web service takes them, the others do not yet
  const keys = new Map<string, IssueKeyView>();
  const hex = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
  const kindOf = (service: string) => Object.values(server.state.resources).flat().find((r) => r.id === service);
  const none = { received: 0, ignored: 0, limited: 0, refused: 0, broken: 0 };
  const keyOf = (service: string): IssueKeyView => {
    const resource = kindOf(service);
    if (!resource) throw new ApiError(404, "Not found", `no resource ${service}`, "not_found");
    const k = keys.get(service) ?? { enabled: false, origins: [], counts: { ...none }, warnings: [], canEdit: true };
    if (!keys.has(service)) keys.set(service, k);
    const address = shows.has("noaddress") ? undefined : "https://kild.example.com";
    k.address = address;
    k.dsn = address && k.key ? `https://${k.key}@kild.example.com/${k.number}` : undefined;
    k.warnings = address ? [] : ["Kild does not know the address it is reached at, so there is no DSN to copy. Set server.public_url, or issues.sdk.url when your apps reach Kild at another address."];
    if (!health(projectOf(resource.environmentId) ?? "", resource.environmentId).enabled) k.warnings.unshift("Grouping errors is off for this project, so nothing sent is kept. Turn on issues.project.");
    return k;
  };
  keys.set("res_web", { enabled: true, number: 1482003915, key: "4f1c9b7e2d3a48c1b5e60f7a8d9c0b1e", origins: ["https://shop.example.com"], counts: { ...none, received: 73, ignored: 1_204, refused: 12, lastAt: iso(start - 4 * MIN) }, warnings: [], canEdit: true });
  const told = (service: string, deployment = "") => {
    const projectId = projectOf(kindOf(service)?.environmentId ?? "") ?? "";
    server.publish(`project.${projectId}.issues`, "issues.sdk.changed", projectId, { case: "json", value: jsonBytes({ service, deployment }) }, false);
  };
  const maps = new Map<string, SourceMapsView>([
    [
      "dep_web_5",
      {
        read: true,
        items: [
          { path: "/assets/index-CTMaL58O.js", bytes: 1_204_551, debugId: "85314830-023f-4cf1-a267-535f4e37bb17" },
          { path: "/assets/checkout-3f2a91bc.js", bytes: 310_020 },
          { path: "/assets/a-very-long-name-of-a-chunk-that-does-not-fit-on-a-phone-9d1e7a20.js", bytes: 48_113 },
        ],
        note: "1 left out, over issues.sourcemaps.max_bytes, issues.sourcemaps.max_file_bytes or issues.sourcemaps.max_files.",
      },
    ],
  ]);
  const mapsOf = (depId: string): SourceMapsView => {
    const d = server.state.deployments.find((y) => y.id === depId);
    if (!d) throw new ApiError(404, "Not found", `no deployment ${depId}`, "not_found");
    return maps.get(depId) ?? { items: [], read: keyOf(d.resourceId).enabled && !!d.finishedAt };
  };

  return {
    key: (service) => wait(() => keyOf(service)),
    setKey: (service, c) =>
      wait(() => {
        const k = keyOf(service);
        const kind = kindOf(service)!.kind;
        if (kind !== "service" && kind !== "static" && kind !== "function") throw unprocessable("Nothing here sends errors", "Only services, static sites and functions run your code. Turn it on for the one that has the SDK in it.", "no_code");
        if (!k.key && !c.enabled) throw new ApiError(409, "Not turned on yet", "This service has no key for errors yet. Send enabled true first (kild issues key <service> --on).", "no_key");
        const bad = c.origins?.find((v) => !/^https?:\/\/[^/*\s]+\/?$/i.test(v));
        if (bad) throw unprocessable("Not the address of a page", `"${bad}" is not an origin: write scheme and name only, such as https://shop.example.com or http://localhost:5173, without a path and without *. To allow every page, leave the list empty.`, "bad_origin");
        if (c.endOld) k.oldKeyUntil = undefined;
        if (c.renew && k.oldKeyUntil) throw new ApiError(409, "The key was renewed not long ago", `The one before still works until ${k.oldKeyUntil}, for pages and deployments that have it. Renewing again would end it now. If nothing uses it any more, end it first (kild issues key <service> --end-old), then renew.`, "old_key_works");
        if (c.renew) [k.key, k.oldKeyUntil] = [hex(), iso(Date.now() + 7 * D)];
        if (c.origins) k.origins = [...new Set(c.origins.map((v) => v.toLowerCase().replace(/\/$/, "")))];
        if (c.enabled !== undefined) k.enabled = c.enabled;
        if (!k.key) [k.key, k.number] = [hex(), 1_000_000_000 + Math.floor(Math.random() * 1e9)];
        told(service);
        return keyOf(service);
      }),
    sendTest: (dsn) =>
      wait(() => {
        if (shows.has("blocked")) throw new ApiError(0, "Your browser could not send to https://kild.example.com", "An ad blocker may stop it, or the address does not answer from here. Try without the blocker, and open the address in a new tab.", "not_reached");
        const [service, k] = [...keys].find(([, x]) => x.dsn === dsn) ?? [];
        if (!service || !k?.enabled) throw new ApiError(404, "Nothing takes errors here", "No service has this number, or it takes no errors from SDKs.", "no_such_key");
        k.counts = { ...k.counts, received: k.counts.received + 1, lastAt: iso(Date.now()) };
        setTimeout(() => {
          const environmentId = kindOf(service)!.environmentId;
          if (!health(projectOf(environmentId) ?? "", environmentId).enabled) return told(service); // counted, not kept
          let r = list.find((x) => x.serviceId === service && x.type === TEST_TYPE);
          if (r) {
            r.count++;
            r.lastSeen = iso(Date.now());
          } else {
            const message = "This is a test. It arrived.";
            const trace: IssueTrace = { language: "javascript", cause: 0, exceptions: [{ type: TEST_TYPE, message, frames: [] }] };
            r = make({ serviceId: service, environmentId, kind: "sdk", trace, message, count: 1, last: server.state.deployments.find((d) => d.resourceId === service && d.state === "active")?.id, report: { ...CHROME, page: "https://kild.example.com", release: undefined, tags: [], breadcrumbs: [{ at: "20", category: "ui.click", message: "Send a test error" }] } }, 0, 0);
            r.firstSeen = r.lastSeen = iso(Date.now());
            r.hours = Array.from({ length: CHART }, (_, i) => (i === CHART - 1 ? 1 : 0));
            list.push(r);
          }
          changed(projectOf(environmentId) ?? "", [r.id]);
          told(service);
        }, latency * 4);
      }),
    sourceMaps: (depId) => wait(() => mapsOf(depId)),
    uploadSourceMap: (depId, path, map) =>
      wait(() => {
        const v = mapsOf(depId);
        const one = { path: path.replace(/\.map$/i, ""), bytes: map.size };
        maps.set(depId, { ...v, items: [...v.items.filter((m) => m.path !== one.path), one].sort((a, b) => a.path.localeCompare(b.path)) });
        told(server.state.deployments.find((y) => y.id === depId)!.resourceId, depId);
        return one;
      }),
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
