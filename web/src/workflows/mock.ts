// The in-browser workflows backend (?mock=1), faithful to core/workflows: the same states, refusals and live events.
// Runs that are in progress really go on, step by step. ?workflows= shows a state (several with commas): empty, none, off,
// many, long, pauses, code (fails between the steps), secret (in the last input), paused, held (by Kild itself), full,
// fail, norights, deployer, still (nothing moves), limits (many customers in line, a rate), hooks (a webhook without a
// check, one without its secret, refused calls, an address nobody reaches, a queue that is gone), undo (a trip whose
// steps are undone: one is at it, one is undone, one stopped halfway).
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { mergeDefs } from "@/settings/store";
import type { RunQuery, WorkflowsApi } from "./api";
import { isOver, isUndoing, undoable } from "./logic";
import type { BulkAction, RunAction, RunStatus, StepKind, Workflow, WorkflowError, WorkflowLimit, WorkflowLine, WorkflowLineKey, WorkflowOldVersion, WorkflowPausedEnv, WorkflowRun, WorkflowRunView, WorkflowStep, WorkflowTurn, WorkflowVersion, WorkflowWebhook, WorkflowWebhookCall } from "./types";

const S = 1000;
const MIN = 60 * S;
const H = 60 * MIN;
const D = 24 * H;
const PAGE = 50; // workflows.page.size
const GLANCE = 30; // workflows.overview.runs

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => (v === undefined ? v : (JSON.parse(JSON.stringify(v)) as T));
const iso = (t: number) => new Date(t).toISOString();
const ms = (t: string | undefined) => (t ? Date.parse(t) : 0);

/** A step the code asks for: how long it takes, how often it fails first, and what it gives. */
interface Plan {
  name: string;
  kind?: StepKind;
  ms: number;
  fails?: number;
  forever?: boolean;
  error?: WorkflowError;
  result?: unknown;
  event?: string;
  match?: string;
  workflow?: string;
  /** A wait without an end of its own. */
  open?: boolean;
  undo?: true;
  undoes?: number;
}
type Row = WorkflowRunView & { /** How it ends once its steps are undone. */ back?: { status: RunStatus; reason?: string }; /** The value its limit counts it under. */ per?: string; plan: Plan[]; /** The plan from the start, for a repeat. */ whole: Plan[] };

const down: WorkflowError = { name: "ConnectionError", message: "connect ECONNREFUSED 10.89.0.7:5432 (postgres.internal)", stack: "ConnectionError: connect ECONNREFUSED 10.89.0.7:5432 (postgres.internal)\n    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:1637:16)\n    at saveOrder (/app/src/orders/save.ts:41:13)\n    at step.run (/app/src/workflows/import.ts:18:22)" };
const SIGNUP: Plan[] = [
  { name: "load the user", ms: 420, result: { id: 4812, mail: "ada@example.com", plan: "free" } },
  { name: "send the welcome mail", ms: 1_300, result: { messageId: "msg_01JH2K8", accepted: true } },
  { name: "wait for the confirmation", kind: "wait", ms: 3 * D, event: "user.confirmed", match: "4812", open: true },
  { name: "give the trial", ms: 800, result: "trial until 2027-02-01" },
];
const IMPORT: Plan[] = [
  { name: "fetch the file", ms: 2_600, result: { rows: 1284, bytes: 918_211 } },
  { name: "check the rows", ms: 5_200, result: { good: 1281, bad: 3 } },
  { name: "save the orders", ms: 9_000, result: { saved: 1281 } },
  { name: "cool down", kind: "sleep", ms: 12 * S },
  { name: "count the stock again", ms: 6_500, result: { products: 311 } },
  { name: "tell the shop", kind: "send", event: "orders.imported", ms: 60, result: { woken: 0, started: [] } },
];
const REPORT: Plan[] = [
  { name: "collect the numbers", ms: 3_800, result: { orders: 412, revenue: "18 204.50 €" } },
  { name: "draw the charts", ms: 6_100, result: "reports/2026-12-31.pdf" },
  { name: "mail it to everybody", ms: 2_200, result: { sent: 14 } },
];
const EXPORT: Plan[] = [
  { name: "gather the data", ms: 12_000, result: { files: 38 }, undo: true },
  { name: "pack it", kind: "call", workflow: "pack-archive", ms: 20_000, result: { url: "exports/4812.zip" } },
  { name: "keep it for a week", kind: "sleep", ms: 7 * D },
  { name: "delete the archive", ms: 300, result: true },
];
const SYNC: Plan[] = [
  { name: "read the changes", ms: 3_400, result: { changes: 27 } },
  { name: "write them to the CRM", ms: 7_200, result: { written: 27 } },
];
const PAID: Plan[] = [
  { name: "find the order", ms: 340, result: { order: 20_418 } },
  { name: "book the payment", ms: 1_900, result: { booked: true } },
  { name: "mail the receipt", ms: 1_100, result: { messageId: "msg_01JH7QD" } },
];
const declined: WorkflowError = { name: "CardError", message: "The card was declined (insufficient_funds)", stack: "CardError: The card was declined (insufficient_funds)\n    at charge (/app/src/trips/pay.ts:33:11)" };
const TRIP: Plan[] = [
  { name: "find the trip", ms: 380, result: { trip: 771, seats: 2 } },
  { name: "reserve the seats", ms: 1_400, result: { hold: "h_8812" }, undo: true },
  { name: "book the hotel", ms: 2_300, result: { booking: "HT-2210" }, undo: true },
  { name: "charge the card", ms: 1_700, error: declined, fails: 0, undo: true },
];
const LIMIT = { atOnce: 2, total: 6, per: "event.data.customer" } satisfies WorkflowLimit;
const LONG = "reconcile-outstanding-invoices-for-every-tenant-of-the-european-region-and-notify-accounting";

/** The trace of a run, from its id alone as on the server. */
export const mockTraceId = (run: string) => [7, 11, 13, 17].map((n) => ([...run].reduce((h, c) => Math.imul(h ^ c.charCodeAt(0), 16777619), n * 0x1000193) >>> 0).toString(16).padStart(8, "0")).join("");

export const mockWorkflows = (() => {
  let instance: WorkflowsApi | null = null;
  return (): WorkflowsApi => (instance ??= createMockWorkflows(mockServer()!, { show: new URLSearchParams(location.search).get("workflows") ?? "" }));
})();

export function createMockWorkflows(server: MockServer, { latency = 160, show = "" }: { latency?: number; show?: string } = {}): WorkflowsApi & { tick(): void } {
  const shows = new Set(show.split(","));
  const t0 = Date.now();
  const scopes = ["instance", "workspace", "project", "environment"] as const;
  mergeDefs([
    { key: "workflows.enabled", title: "Durable workflows", description: "Lets services and functions turn on Workflows.", kind: "bool", default: true, group: "Workflows", scopes: ["instance"], client: true },
    { key: "workflows.versions.max_age", title: "Keep an old version for runs that wait for you", description: "How long a version that was replaced stays for runs that are paused or stopped.", kind: "duration", default: 3 * D, unit: "ms", group: "Workflows", scopes: [...scopes], client: true },
  ]);

  let seq = 0;
  const newId = () => `run_${(0x5f3a9c1e7b + ++seq * 7919 * 104729).toString(36).padStart(20, "01jh2k8m4q9x")}`;
  const nameOf = (env: string, id: string) => server.state.resources[env]?.find((r) => r.id === id)?.name ?? id;
  const version = (id: string | undefined, kept?: WorkflowVersion["kept"]): WorkflowVersion | undefined => {
    const d = server.state.deployments.find((x) => x.id === id);
    return d && { id: d.id, title: d.title ?? "", commitSha: d.commitSha, createdAt: d.createdAt, state: d.state, kept };
  };
  const CURRENT: Record<string, string> = { res_api: "dep_api_2", res_worker: "dep_worker_2" };

  /** A run that began `age` ago, brought to where its plan is by now. */
  const make = (serviceId: string, workflow: string, plan: Plan[], age: number, o: Partial<Row> = {}): Row => {
    const at = iso(Date.now() - age);
    const r: Row = {
      id: newId(), workflow, serviceId, serviceName: "", environmentId: "env_staging", event: "start", status: "running", steps: 0, stepsDone: 0, attempt: 0, busy: false, bytes: 0, canAct: true,
      createdAt: at, startedAt: at, updatedAt: at, deploymentId: CURRENT[serviceId], input: { from: "demo" }, inputSize: 0, resultSize: 0, repeats: [], timeline: [], plan: clone(plan), whole: plan, ...o,
      ...(workflow === "sync-customer" && { per: String((o.input as { customer?: string } | undefined)?.customer ?? "(none)"), queued: true, status: "waiting" as const, startedAt: undefined, deploymentId: undefined }),
    };
    r.inputSize = JSON.stringify(r.input ?? null).length;
    go(r, Date.now());
    return r;
  };

  const count = (r: Row) => {
    r.steps = r.timeline.filter((s) => !s.undoes).length;
    r.stepsDone = r.timeline.filter((s) => !s.undoes && (s.state === "done" || s.state === "failed")).length;
    const open = r.timeline.findLast((s) => s.state === "open");
    r.now = ["done", "cancelled"].includes(r.status) ? undefined : ((open ?? (isUndoing(r) ? r.timeline.at(-1) : undefined))?.name ?? r.error?.step);
    r.busy = !!open?.busy;
    r.bytes = r.inputSize + r.timeline.reduce((n, s) => n + s.size, 0);
  };
  const end = (r: Row, status: RunStatus, at: number, error?: WorkflowError) => {
    Object.assign(r, { status, error, queued: undefined, endedAt: iso(at), updatedAt: iso(at), nextAt: undefined, plan: [] });
    for (const s of r.timeline) if (s.state === "open") Object.assign(s, { state: "skipped", busy: undefined, dueAt: undefined });
    if (r.undo === "running") r.undo = "done";
    if (status === "done") r.result = { ok: true };
    r.resultSize = status === "done" ? 11 : 0;
  };
  /** Ends it once its steps are undone, the last one first. bad: this one cannot be. */
  const takeBack = (r: Row, status: RunStatus, at: number, error?: WorkflowError, reason?: string, bad?: string) => {
    for (const s of r.timeline) if (s.state === "open") Object.assign(s, { state: "skipped", busy: undefined, dueAt: undefined });
    const l = undoable(r);
    if (!l.length) return void Object.assign((end(r, status, at, error), r), { reason });
    Object.assign(r, { undo: "running", back: { status, reason }, error, status: "running", reason: undefined, nextAt: undefined, updatedAt: iso(at) });
    r.plan = l.map((name) => ({ name: `${name}#undo`, kind: "undo", ms: 2_400, undoes: r.timeline.find((s) => s.name === name)!.position, result: undefined, ...(name === bad && { ms: 600, error: { name: "HotelError", message: "The booking HT-2210 can no longer be cancelled for free" }, forever: true }) }));
  };
  /** What happened until `now`. Answers whether something did. */
  const go = (r: Row, now: number): boolean => {
    let moved = false;
    if (r.queued) return false;
    while (r.status === "running" || r.status === "waiting") {
      const p = r.plan[0];
      let s = r.timeline.findLast((x) => x.state === "open");
      if (!p) {
        end(r, r.back?.status ?? "done", ms(r.timeline.at(-1)?.endedAt) || now, r.error);
        if (r.back) r.reason = r.back.reason;
        moved = true;
        break;
      }
      if (!s) {
        const kind = p.kind ?? "run";
        const from = Math.max(ms(r.startedAt), ...r.timeline.map((x) => ms(x.endedAt))) + 15;
        s = { position: r.timeline.length + 1, name: p.name, kind, state: "open", attempt: 0, retries: 5, askedAt: iso(from), startedAt: iso(from + 5), size: 0, tries: [], event: p.event, match: p.match, workflow: p.workflow, undo: p.undo, undoes: p.undoes };
        if (kind === "call") Object.assign(s, { runId: newId(), runStatus: "running" });
        r.timeline.push(s);
        if (kind === "sleep" || (kind === "wait" && !p.open)) s.dueAt = iso(from + p.ms);
        if (kind === "wait") s.timeoutMs = p.ms;
        if (kind === "wait" && p.open) s.dueAt = iso(from + p.ms);
        moved = true;
      }
      const waits = s.kind === "sleep" || s.kind === "wait" || s.kind === "call";
      r.status = waits ? "waiting" : "running";
      r.nextAt = waits && s.dueAt ? s.dueAt : undefined;
      const began = s.tries.length && s.dueAt ? ms(s.dueAt) : ms(s.startedAt);
      if (!waits && now < began) {
        s.busy = undefined;
        r.nextAt = s.dueAt;
        break;
      }
      if (now < began + p.ms) {
        if (!waits && !s.busy) moved = true;
        s.busy = waits ? undefined : true;
        break;
      }
      moved = true;
      const over = began + p.ms;
      if (p.error && (p.forever || s.tries.length < (p.fails ?? 0))) {
        s.attempt++;
        s.tries.push({ at: iso(began), ms: p.ms, error: p.error });
        s.busy = undefined;
        if (s.attempt > s.retries) {
          Object.assign(s, { state: "failed", endedAt: s.undoes ? undefined : iso(over), error: p.error, dueAt: undefined });
          if (s.undoes) {
            hold(r, "stopped", `Undoing step \`${s.name.slice(0, -5)}\` failed: ${p.error.name}: ${p.error.message}. Not undone: ${undoable(r).map((x) => `\`${x}\``).join(", ")}. Continue the run to try again, or move it to the current version if the fix is there. Cancel it to leave them as they are.`);
            break;
          }
          takeBack(r, "failed", over, { ...p.error, step: s.name }, undefined, shows.has("undo") && r.key === "trip-702" ? "book the hotel" : undefined);
          if (!isUndoing(r)) break;
          continue;
        }
        s.dueAt = iso(over + 5 * S * 2 ** (s.attempt - 1));
        continue;
      }
      Object.assign(s, { state: "done", endedAt: iso(over), busy: undefined, dueAt: undefined, result: p.result ?? null, size: JSON.stringify(p.result ?? null).length });
      if (s.kind === "call") s.runStatus = "done";
      r.updatedAt = iso(over);
      r.plan.shift();
    }
    count(r);
    return moved;
  };

  const broken = (p: Plan[], at: number, error: WorkflowError, retries?: number): Plan[] => p.map((x, i) => (i === at ? { ...x, error, forever: true, ms: 700, ...(retries !== undefined && { fails: retries }) } : x));
  const hold = (r: Row, status: "paused" | "stopped", reason: string, o: Partial<Row> = {}) => {
    for (const s of r.timeline) if (s.state === "open") s.busy = undefined;
    Object.assign(r, { status, reason, nextAt: undefined, ...o });
    count(r);
    return r;
  };
  const GONE = "This run began in a version of the app that does not run any more. Move it to the current version: its finished steps stay done, and it stops again if the code asks for other ones. Or run it again from the start.";
  const CHANGED = "Step 3 was `check the stock (run)` and is now `save the orders (run)`. The code of the workflow has changed since this run began. Deploy the version it began with, or run it again from a step before the change.";

  const rows: Row[] = [];
  if (!shows.has("empty") && !shows.has("none")) {
    const user = (n: number) => ({ event: "user.created", key: undefined, input: { id: n, mail: `user${n}@example.com`, from: "landing page" } });
    rows.push(
      make("res_api", "invoice-paid", PAID, 7 * MIN, { event: "webhook", input: { id: "evt_1Qx7Lk2eZvKYlo2C", type: "invoice.paid", data: { object: { id: "in_1Qx7Lj", amount_paid: 4_900 } } } }),
      make("res_api", "invoice-paid", PAID, 52 * MIN, { event: "webhook", input: { id: "evt_1Qx6Zb2eZvKYlo2C", type: "invoice.paid", data: { object: { id: "in_1Qx6Za", amount_paid: 12_900 } } } }),
      make("res_api", "import-orders", IMPORT, 4 * S, { event: "schedule", input: { scheduledAt: iso(t0 - 4 * S) } }),
      make("res_api", "sign-up", SIGNUP, 11 * MIN, user(4812)),
      make("res_api", "sign-up", SIGNUP, 2 * H, user(4809)),
      make("res_api", "sign-up", SIGNUP, 26 * H, user(4790)),
      make("res_api", "export-my-data", EXPORT, 2 * D, { key: "user-4711", input: { user: 4711 }, deploymentId: "dep_api_1" }),
      make("res_api", "import-orders", broken(IMPORT, 2, down), 3 * H, { event: "schedule" }),
      hold(make("res_api", "export-my-data", EXPORT.slice(0, 1).concat({ ...EXPORT[1]!, ms: 9 * D }), 5 * H, { key: "user-4655", input: { user: 4655 } }), "paused", "by Grace Hopper"),
      hold(make("res_api", "import-orders", [IMPORT[0]!, IMPORT[1]!, { name: "check the stock", ms: 9 * D }], 27 * H, { deploymentId: undefined, event: "schedule" }), "stopped", GONE),
      hold(make("res_api", "sign-up", [SIGNUP[0]!, SIGNUP[1]!, { name: "check the stock", ms: 9 * D }], 3 * D, { ...user(4702), deploymentId: "dep_api_1" }), "stopped", CHANGED),
      make("res_worker", "nightly-report", broken(REPORT, 1, { name: "TimeoutError", message: "The app gave no answer within 5m (workflows.step.timeout)" }), 30 * H, { event: "schedule" }),
    );
    for (let i = 1; i <= 7; i++) rows.push(make("res_worker", "nightly-report", REPORT, i * D + 9 * H, { event: "schedule" }));
    for (let i = 1; i <= (shows.has("many") ? 240 : 18); i++) {
      rows.push(make("res_api", "import-orders", i % 11 === 7 ? broken(IMPORT, 2, down) : IMPORT.map((p) => ({ ...p, ms: p.ms * (1 + ((i * 37) % 50) / 100), ...(i % 5 === 0 && p.name === "save the orders" && { error: down, fails: 2 }) })), 3 * H + i * H, { event: "schedule" }));
      if (i % 3 === 0) rows.push(make("res_api", "sign-up", SIGNUP.map((p) => (p.open ? { ...p, open: false, ms: 40 * MIN } : p)), 4 * D + i * H, user(4700 - i)));
    }
    const off = make("res_api", "sign-up", SIGNUP, 6 * H, user(4801));
    end(off, "cancelled", t0 - 5 * H);
    count(Object.assign(off, { reason: "by Ada Lovelace" }));
    rows.push(off);
    // One customer has many changes, the others few: they take turns all the same.
    const sync = (per: string, n: number) => {
      for (let i = 0; i < n; i++) rows.push(make("res_api", "sync-customer", SYNC.map((p) => ({ ...p, ms: p.ms * (1 + ((i * 29) % 70) / 100) })), (n - i) * 9 * S, { event: "customer.changed", input: { customer: per } }));
    };
    const big = shows.has("limits");
    sync("acme", big ? 412 : 3);
    sync("globex", big ? 3 : 1);
    if (big) sync("initech", 1);
    if (big) for (const [i, c] of ["umbrella", "hooli", "stark-industries", "wayne-enterprises", "tyrell", "cyberdyne", "(none)", "a-customer-with-a-very-long-name-of-the-european-region-0000000001"].entries()) sync(c, 9 - i);
    // The code between the steps throws, and is tried again.
    if (shows.has("code")) {
      const r = make("res_api", "sign-up", [SIGNUP[0]!, { name: "never", ms: 9 * D }], MIN, user(4813));
      r.timeline.pop();
      count(Object.assign(r, { attempt: 2, nextAt: iso(t0 + 40 * S), error: { name: "TypeError", message: "Cannot read properties of undefined (reading 'mail')", stack: "TypeError: Cannot read properties of undefined (reading 'mail')\n    at signup (/app/src/workflows/signup.ts:9:31)" } }));
      rows.push(r);
    }
    // As many as workflows.run.max_steps, every second one a pause.
    if (shows.has("pauses")) rows.push(make("res_api", "sign-up", Array.from({ length: 1000 }, (_, i) => (i % 2 ? { name: "a minute", kind: "sleep" as const, ms: MIN } : { name: "look", ms: 900 })), 510 * MIN, { key: "pauses" }));
    if (shows.has("undo")) {
      const trip = (age: number, key: string, o: Partial<Row> = {}) => rows.push(make("res_api", "book-trip", TRIP.map((p) => (p.error ? { ...p, forever: true } : p)), age, { key, input: { trip: key }, ...o }));
      trip(170 * S, "trip-771");
      trip(40 * MIN, "trip-744");
      trip(3 * H, "trip-702");
    }
    if (shows.has("long"))
      rows.push(
        make("res_api", LONG, [{ name: "collect the invoices that no payment of the last ninety days could be matched with", ms: 4_000, result: { text: "x".repeat(900) } }, ...broken(IMPORT, 0, { name: "org.springframework.dao.DataAccessResourceFailureException", message: `Unable to acquire JDBC Connection for tenant 'acme-europe-west' ${"[HikariPool-1 - Connection is not available, request timed out after 30000ms.] ".repeat(4)}` })], 50 * MIN, { key: "tenant-of-the-european-region-with-a-very-long-name-0000000000001", event: "billing.invoices.reconciliation.requested" }),
        make("res_api", LONG, Array.from({ length: 140 }, (_, i) => ({ name: `page ${i + 1} of the customers`, ms: 300 + ((i * 83) % 900), result: i })), 3 * MIN),
      );
  }
  const bad = shows.has("hooks");
  const queues: Workflow["queues"] = [{ name: "orders" }];
  const flows: Omit<Workflow, "counts" | "last" | "serviceName" | "queued">[] =
    shows.has("empty") || shows.has("none")
      ? []
      : [
          { name: "sign-up", serviceId: "res_api", environmentId: "env_staging", events: ["user.created"], schedules: [], queues: [], ...(bad && { webhook: { check: "open" as const } }) },
          { name: "import-orders", serviceId: "res_api", environmentId: "env_staging", events: ["orders.import"], schedules: [{ cron: "0 * * * *", timezone: "Europe/Berlin", next: iso(Math.ceil(t0 / H) * H) }], queues: bad ? [{ name: "orders", problem: "There is no queue named orders in this environment. Create it, or correct the name in the code and deploy." }] : queues },
          { name: "invoice-paid", serviceId: "res_api", environmentId: "env_staging", events: [], schedules: [], queues: [], webhook: { check: "stripe", ...(bad && { noSecret: true }) } },
          { name: "export-my-data", serviceId: "res_api", environmentId: "env_staging", events: [], schedules: [], queues: [] },
          { name: "sync-customer", serviceId: "res_api", environmentId: "env_staging", events: ["customer.changed"], schedules: [], queues: [], limit: LIMIT, ...(shows.has("limits") && { rate: { starts: 20, everyMs: MIN } }) },
          { name: "nightly-report", serviceId: "res_worker", environmentId: "env_staging", events: [], schedules: [{ cron: "0 3 * * *", next: iso(Math.ceil(t0 / D) * D + 3 * H) }], queues: [] },
          ...(shows.has("undo") ? [{ name: "book-trip", serviceId: "res_api", environmentId: "env_staging", events: ["trip.ordered"], schedules: [], queues: [] }] : []),
          ...(shows.has("long") ? [{ name: LONG, serviceId: "res_api", environmentId: "env_staging", events: ["billing.invoices.reconciliation.requested"], schedules: [], queues: [] }] : []),
        ];
  // ---- webhooks: an address and a secret each, and the last calls
  const random = (n: number) => Array.from({ length: n }, () => "abcdefghijklmnopqrstuvwxyz234567"[Math.floor(Math.random() * 32)]).join("");
  const newAddress = () => `https://kild.example.com/wf/${random(32)}`;
  const paid = rows.filter((r) => r.workflow === "invoice-paid");
  const hooks = new Map<string, WorkflowWebhook & { value?: string }>(
    flows
      .filter((w) => w.webhook)
      .map((w) => [
        w.name,
        {
          address: newAddress(),
          reachable: !bad,
          check: w.webhook!.check,
          secret: w.webhook!.check !== "open" && !w.webhook!.noSecret,
          ...(w.name === "invoice-paid" && !bad && { value: `whsec_${random(32)}`, secretAt: iso(t0 - 9 * D) }),
          calls:
            w.name !== "invoice-paid"
              ? []
              : bad
                ? [
                    { at: iso(t0 - 2 * MIN), status: 401, bytes: 2_914, times: 14, reason: "No secret is set to check it with. Set the one that the sender uses." },
                    { at: iso(t0 - 26 * MIN), status: 401, bytes: 88, times: 1, reason: "It has no usable Stripe-Signature header. Only Stripe may call this address." },
                  ]
                : [
                    { at: paid[0]!.createdAt, status: 202, bytes: 3_120, run: paid[0]!.id },
                    { at: iso(t0 - 48 * MIN), status: 200, bytes: 2_871, run: paid[1]!.id, reason: "It came before, and started this run then." },
                    { at: iso(t0 - 51 * MIN), status: 401, bytes: 2_871, times: 1, reason: "It was signed 51m ago, and 5m is the most (workflows.webhook.tolerance). Somebody sent an old call again, or a clock is wrong." },
                    { at: paid[1]!.createdAt, status: 202, bytes: 2_871, run: paid[1]!.id },
                  ],
        },
      ]),
  );
  const hookOf = (service: string, name: string) => {
    const w = flows.find((x) => x.serviceId === service && x.name === name && x.webhook);
    return { w: w ?? fail(new ApiError(404, "Not found", `The workflow \`${name}\` has no webhook in the running version.`, "not_found")), h: hooks.get(name)! };
  };
  const hookView = (h: WorkflowWebhook & { value?: string }): WorkflowWebhook => clone({ ...h, value: undefined });
  const limited = () => rows.filter((r) => r.workflow === "sync-customer" && !isOver(r));
  /** Free places go to the value of per that got one the longest ago. */
  const serve = () => {
    for (;;) {
      const l = limited();
      const has = (per?: string) => l.filter((r) => !r.queued && (!per || r.per === per)).length;
      const next = l.filter((r) => r.queued && has(r.per) < LIMIT.atOnce && has() < LIMIT.total).sort((a, b) => (turn.get(a.per!) ?? 0) - (turn.get(b.per!) ?? 0) || a.createdAt.localeCompare(b.createdAt))[0];
      if (!next) return;
      turn.set(next.per!, ++turns);
      Object.assign(next, { queued: undefined, status: "running", startedAt: iso(Date.now()), deploymentId: CURRENT.res_api });
      go(next, Date.now());
    }
  };
  const turn = new Map<string, number>();
  let turns = 0;
  serve();
  const holdOf = (per: string): WorkflowTurn["by"] => (limited().filter((r) => !r.queued && r.per === per).length >= LIMIT.atOnce ? "atOnce" : "total");
  let paused: WorkflowPausedEnv[] = shows.has("paused") ? [{ environmentId: "env_staging", at: iso(t0 - 20 * MIN), reason: "by Ada Lovelace: moving the database" }] : shows.has("held") ? [{ environmentId: "env_staging", at: iso(t0 - 2 * MIN), byKild: true, reason: "Staging goes back in time. Its workflows go on when that is done" }] : [];

  const project = server.state.environments.find((e) => e.id === "env_staging")?.projectId ?? "";
  const changed = (ids: string[]) => void server.publish(`project.${project}.workflows`, "workflows.changed", project, { case: "json", value: jsonBytes({ ids }) }, false);
  const tick = () => {
    if (paused.length) return;
    const ids = rows.filter((r) => !(r.serviceId === "res_worker") && !(r.error && r.status === "running" && !r.undo) && go(r, Date.now())).map((r) => r.id);
    serve();
    if (ids.length) changed(ids);
  };
  if (!shows.has("still") && latency) setInterval(tick, 400);

  const view = (r: Row): WorkflowRunView => {
    const { plan: _p, whole: _w, per: _pe, back: _b, ...v } = r;
    const held = !["running", "waiting"].includes(r.status) ? undefined : paused.length ? "The workflows of this environment are paused." : r.serviceId === "res_worker" ? CRASHED : undefined;
    const asleep = r.deploymentId === "dep_api_1";
    const ahead = r.queued ? limited().filter((x) => x.per === r.per && (!x.queued || x.createdAt < r.createdAt)) : [];
    const turnOf: WorkflowTurn | undefined = r.queued ? { key: r.per, per: LIMIT.per, by: holdOf(r.per!), most: holdOf(r.per!) === "total" ? LIMIT.total : LIMIT.atOnce, since: r.createdAt, before: ahead.filter((x) => x.queued).length, running: ahead.filter((x) => !x.queued).map((x) => x.id) } : undefined;
    return clone({ ...v, turn: turnOf, traceId: mockTraceId(r.id), serviceName: nameOf(r.environmentId, r.serviceId), canAct: !shows.has("norights"), held, version: version(r.deploymentId, asleep ? "asleep" : undefined), current: r.serviceId === "res_worker" ? undefined : version(CURRENT[r.serviceId]) });
  };
  const rowOf = (r: Row): WorkflowRun => {
    const { timeline: _t, turn: _u, traceId: _tr, input: _i, result: _r, version: _v, current: _c, ...v } = view(r);
    return v;
  };
  const CRASHED = "The service is not running. Deploy it, or resume it if it was paused.";

  const notFound = () => new ApiError(404, "Run not found", "It was deleted, or it ended longer ago than workflows.retention. Or you may not see its environment. Reload the list.", "run_not_found");
  const conflict = (detail: string) => new ApiError(409, "Not possible now", detail, "workflow_conflict");
  const find = (id: string) => rows.find((r) => r.id === id) ?? fail(notFound());
  const fits = (q: RunQuery) => (r: Row) =>
    (!q.environment || r.environmentId === q.environment) &&
    (!q.service || r.serviceId === q.service) &&
    (!q.deployment || r.deploymentId === q.deployment) &&
    (!q.workflow || r.workflow === q.workflow) &&
    (!q.per || r.per === q.per) &&
    (!q.status?.length || q.status.includes(r.status)) &&
    (!q.q || r.id.startsWith(q.q) || r.key === q.q || (q.q.length >= 4 && r.id.endsWith(q.q)));
  const sorted = () => rows.toSorted((a, b) => b.createdAt.localeCompare(a.createdAt) || b.id.localeCompare(a.id));
  const wait = async <T>(f: () => T): Promise<T> => {
    if (latency) await sleep(latency + Math.random() * latency);
    if (shows.has("fail")) throw new ApiError(507, "The file of workflows cannot be used", "The server's disk or its memory failed (disk I/O error). Look at both with kild doctor, then try again.", "workflows_storage_failing");
    return f();
  };

  const CAN: Record<BulkAction, RunStatus[]> = { cancel: ["running", "waiting", "paused", "stopped"], pause: ["running", "waiting"], resume: ["paused", "stopped"], retry: ["failed", "stopped"], move: ["running", "waiting", "paused", "stopped"] };
  const PAST: Record<BulkAction, string> = { cancel: "cancelled", pause: "paused", resume: "continued", retry: "retried", move: "moved" };
  /** The step goes on with a good end: whoever retries a run has mended something. */
  const again = (r: Row) => {
    const s = r.timeline.findLast((x) => x.state === "failed" || x.state === "open");
    if (!r.plan.length) r.plan = clone(r.whole.slice(s ? s.position - 1 : 0));
    for (const p of r.plan) if (p.ms > D && !p.kind) p.ms = 3_000;
    if (r.plan[0]) r.plan[0] = { ...r.plan[0], error: undefined, ms: Math.max(r.plan[0].ms, 2_500) };
    if (s) Object.assign(s, { state: "open", endedAt: undefined, error: undefined, dueAt: s.kind === "run" ? iso(Date.now()) : s.dueAt, startedAt: s.tries.length || s.kind !== "run" ? s.startedAt : iso(Date.now()) });
    Object.assign(r, { status: "running", reason: undefined, error: r.undo && r.error, endedAt: undefined, updatedAt: iso(Date.now()) });
    go(r, Date.now());
  };
  const change = (r: Row, a: BulkAction, undo = false) => {
    if (a === "retry" && r.status === "failed" && r.undo) throw conflict("This run (failed) cannot be retried: its steps were undone. Run it again from the start instead.");
    if (!CAN[a].includes(r.status)) throw conflict(`This run (${r.status}) cannot be ${PAST[a]}: ${a === "retry" ? "it has not failed" : a === "resume" ? "it is neither paused nor stopped" : a === "pause" && !["done", "failed", "cancelled"].includes(r.status) ? "it does not run" : "it is over"}.`);
    if (a === "cancel" && undo && !r.undo) {
      takeBack(r, "cancelled", Date.now(), undefined, `by ${server.state.user.name}`);
      go(r, Date.now());
    } else if (a === "cancel" && r.back) {
      const rest = undoable(r).map((x) => `\`${x}\``).join(", ");
      end(r, r.back.status, Date.now(), r.error);
      Object.assign(r, { undo: "partly", reason: `by ${server.state.user.name}, with these steps not undone: ${rest}` });
      count(r);
    } else if (a === "cancel") {
      end(r, "cancelled", Date.now());
      r.reason = `by ${server.state.user.name}`;
      count(r);
    } else if (a === "pause") hold(r, "paused", `by ${server.state.user.name}`, { queued: undefined });
    else if (a === "resume" && r.reason === GONE) hold(r, "stopped", GONE);
    else {
      if (a === "move") r.deploymentId = CURRENT[r.serviceId];
      again(r);
    }
  };

  return {
    tick,
    overview: () =>
      wait(() => {
        const on = !shows.has("empty");
        const old: WorkflowOldVersion[] = rows.some((r) => r.deploymentId === "dep_api_1" && !["done", "failed", "cancelled"].includes(r.status))
          ? [{ deploymentId: "dep_api_1", serviceId: "res_api", serviceName: nameOf("env_staging", "res_api"), environmentId: "env_staging", runs: 2, undecided: 1, state: "asleep", title: version("dep_api_1")?.title, commitSha: version("dep_api_1")?.commitSha, createdAt: version("dep_api_1")?.createdAt }]
          : [];
        return {
          enabled: !shows.has("off"),
          canAct: shows.has("norights") ? [] : server.state.environments.map((e) => e.id),
          paused: clone(paused),
          canManage: shows.has("norights") || shows.has("deployer") ? [] : server.state.environments.map((e) => e.id),
          hasRuns: rows.length > 0,
          problems: shows.has("full") ? [{ environmentId: "env_staging", problem: "The file of workflows is nearly full: 93 % of 1 GiB (projdb.file.max_bytes). No new run starts until ended runs are deleted. Raise the limit, or keep ended runs for less time (workflows.retention)." }] : [],
          versions: old,
          apps: !on
            ? []
            : [
                shows.has("none")
                  ? { serviceId: "res_api", serviceName: nameOf("env_staging", "res_api"), environmentId: "env_staging", deploymentId: "dep_api_2", askedAt: iso(t0 - 40 * S), problem: "No workflow handler answers at /.kild/workflows (status 404: Cannot GET /.kild/workflows). Add the handler of the Workflows SDK to the app at this path, for every method and before any catch-all route, and deploy again." }
                  : { serviceId: "res_api", serviceName: nameOf("env_staging", "res_api"), environmentId: "env_staging", deploymentId: "dep_api_2", askedAt: iso(t0 - 3 * H), sdk: "@kild/workflows/0.1.0" },
                ...(shows.has("none") ? [] : [{ serviceId: "res_worker", serviceName: nameOf("env_staging", "res_worker"), environmentId: "env_staging", askedAt: iso(t0 - 2 * D), unreachable: CRASHED, since: iso(t0 - 25 * MIN), again: iso(Date.now() + 40 * S) }]),
              ],
          workflows: flows.map((flow) => {
            const h = hooks.get(flow.name);
            const w = { ...flow, ...(h && { webhook: { check: h.check, noSecret: h.check !== "open" && !h.secret, address: shows.has("norights") ? undefined : h.address } }) };
            const mine = sorted().filter((r) => r.workflow === w.name && r.serviceId === w.serviceId);
            const n = (s: RunStatus) => mine.filter((r) => r.status === s).length;
            return { ...w, queued: mine.filter((r) => r.queued).length, serviceName: nameOf(w.environmentId, w.serviceId), counts: { running: n("running"), waiting: n("waiting"), paused: n("paused"), stopped: n("stopped"), failed: n("failed") }, last: mine.slice(0, GLANCE).map((r) => ({ id: r.id, status: r.status, createdAt: r.createdAt, endedAt: r.endedAt })) };
          }),
        };
      }),
    runs: (_p, q, before) =>
      wait(() => {
        const all = sorted().filter(fits(q));
        const from = before ? all.findIndex((r) => r.id === before) + 1 : 0;
        const items = all.slice(from, from + PAGE);
        return { items: items.map(rowOf), next: from + PAGE < all.length ? items.at(-1)!.id : undefined };
      }),
    run: (_p, id) => wait(() => view(find(id))),
    step: (_p, id, position) =>
      wait(() => {
        const r = find(id);
        const own: WorkflowStep = { position: 0, name: r.workflow, kind: "run", state: r.status === "done" ? "done" : "open", attempt: 0, retries: 0, askedAt: r.createdAt, size: r.resultSize, tries: [] };
        return clone({ ...(position ? (r.timeline.find((s) => s.position === position) ?? fail(notFound())) : { ...own, result: r.result }), input: position ? undefined : shows.has("secret") ? { mail: "ada@example.com", token: "[REDACTED]" } : r.input, headers: !position && r.event === "webhook" ? { "content-type": "application/json; charset=utf-8", "user-agent": "Stripe/1.0 (+https://stripe.com/docs/webhooks)" } : undefined, mask: !position && shows.has("secret") ? "[REDACTED]" : undefined });
      }),
    act: (_p, id, a: RunAction, step, undo) =>
      wait(() => {
        const r = find(id);
        if (a === "rerun") {
          const from = step ?? 0;
          const copy = make(r.serviceId, r.workflow, r.whole, 0, { originId: r.id, input: r.input, key: undefined, event: r.event });
          if (from > 1) {
            const at = iso(Date.now());
            copy.timeline = clone(r.timeline.slice(0, from - 1)).map((s) => ({ ...s, takenOver: true, askedAt: at, startedAt: at, endedAt: at, tries: [] }));
            copy.plan = clone(r.whole.slice(from - 1)).map((p) => ({ ...p, error: undefined, ms: p.ms > D && !p.kind ? 3_000 : p.ms }));
            go(copy, Date.now());
          }
          rows.push(copy);
          changed([copy.id]);
          return view(copy);
        }
        change(r, a, undo);
        changed([r.id]);
        return view(r);
      }),
    line: (service, name) =>
      wait((): WorkflowLine => {
        const w = flows.find((x) => x.serviceId === service && x.name === name) ?? fail(new ApiError(404, "Not found", `The service has no workflow named \`${name}\` in this environment.`, "not_found"));
        const by = new Map<string, WorkflowLineKey>();
        for (const r of limited().sort((a, b) => a.createdAt.localeCompare(b.createdAt))) {
          const k = by.get(r.per!) ?? { key: r.per!, running: 0, waiting: 0, runs: [] };
          by.set(k.key, k);
          if (r.queued) Object.assign(k, { waiting: k.waiting + 1, since: k.since ?? r.createdAt, by: holdOf(k.key) });
          else k.running = k.runs.push(r.id);
        }
        const keys = w.limit ? [...by.values()].sort((a, b) => b.waiting - a.waiting) : [];
        return { limit: w.limit, rate: w.rate, running: keys.reduce((n, k) => n + k.running, 0), waiting: keys.reduce((n, k) => n + k.waiting, 0), keys, more: shows.has("limits") ? 3 : 0 };
      }),
    count: (_p, what) => wait(() => ({ changed: 0, count: pick(what).length, undo: what.action === "cancel" ? pick(what).filter((r) => !r.undo && undoable(r).length).length : 0, undoing: what.action === "cancel" ? pick(what).filter(isUndoing).length : 0 })),
    bulk: (_p, what) =>
      wait(() => {
        const l = pick(what);
        for (const r of l) change(r, what.action, what.undo);
        changed(l.map((r) => r.id));
        return { changed: l.length, count: l.length };
      }),
    start: (env, body) =>
      wait(() => {
        const w = flows.find((x) => x.name === body.workflow && x.environmentId === env && (!body.service || [x.serviceId, nameOf(env, x.serviceId)].includes(body.service)));
        if (!w) throw new ApiError(404, "Not found", `No service here has the workflow \`${body.workflow}\`.`, "workflow_not_found");
        const same = body.key && rows.find((r) => r.workflow === w.name && r.key === body.key && r.status !== "cancelled");
        if (same) return { id: same.id, created: false };
        const r = make(w.serviceId, w.name, rows.find((x) => x.workflow === w.name)?.whole ?? IMPORT, 0, { key: body.key, input: body.data });
        r.whole = r.plan = clone(r.whole).map((p) => ({ ...p, error: undefined }));
        rows.push(r);
        changed([r.id]);
        return { id: r.id, created: true };
      }),
    send: (env, body) =>
      wait(() => {
        const woken = rows.filter((r) => r.environmentId === env && r.timeline.some((s) => s.state === "open" && s.kind === "wait" && s.event === body.name && (!s.match || s.match === body.match)));
        for (const r of woken) {
          const s = r.timeline.at(-1)!;
          Object.assign(s, { state: "done", endedAt: iso(Date.now()), dueAt: undefined, result: body.data ?? null, size: JSON.stringify(body.data ?? null).length });
          r.plan.shift();
          r.status = "running";
          go(r, Date.now());
        }
        const started = flows.filter((w) => w.events.includes(body.name)).map((w) => {
          const r = make(w.serviceId, w.name, rows.find((x) => x.workflow === w.name)?.whole ?? IMPORT, 0, { event: body.name, input: body.data });
          rows.push(r);
          return r.id;
        });
        changed([...woken.map((r) => r.id), ...started]);
        return { id: body.id ?? newId(), started, woken: woken.length };
      }),
    hold: (env, reason) =>
      wait(() => {
        paused = [{ environmentId: env, at: iso(Date.now()), reason: `by ${server.state.user.name}${reason ? `: ${reason}` : ""}` }];
        changed([]);
      }),
    goOn: (env) =>
      wait(() => {
        paused = paused.filter((p) => p.environmentId !== env);
        changed([]);
      }),
    refresh: () => wait(() => changed([])),
    hook: (service, name) => wait(() => hookView(hookOf(service, name).h)),
    hookSecret: (service, name) => wait(() => ({ secret: hookOf(service, name).h.value ?? fail(new ApiError(404, "There is no secret", "Calls of this webhook are not checked, or the sender's secret was not given to Kild yet.", "no_secret")) })),
    setHookSecret: (service, name, { secret, now }) =>
      wait(() => {
        const { h } = hookOf(service, name);
        if (!secret && h.check === "stripe") throw new ApiError(422, "Stripe makes the secret", "Add the address as an endpoint at Stripe, and give Kild the signing secret that Stripe shows for it. It begins with whsec_.", "secret_required");
        if (secret && h.check === "stripe" && !secret.startsWith("whsec_")) throw new ApiError(422, "Not usable", "The signing secret of Stripe begins with whsec_. It is on the page of the endpoint at Stripe, under Signing secret. An API key (sk_…) is something else.", "invalid");
        Object.assign(h, { prevUntil: h.secret && !now ? iso(Date.now() + D) : undefined, secret: true, value: secret ?? `whsec_${random(32)}`, secretAt: iso(Date.now()) });
        changed([]);
        return { secret: h.value!, prevUntil: h.prevUntil };
      }),
    newHookAddress: (service, name) =>
      wait(() => {
        const { h } = hookOf(service, name);
        h.address = newAddress();
        changed([]);
        return hookView(h);
      }),
    testHook: (service, name, data) =>
      wait((): WorkflowWebhookCall => {
        const { w, h } = hookOf(service, name);
        const call: WorkflowWebhookCall = { at: iso(Date.now()), status: 202, bytes: JSON.stringify(data ?? null).length, test: true };
        if (h.check !== "open" && !h.secret) Object.assign(call, { status: 401, reason: "No secret is set to check it with. Set the one that the sender uses." });
        else {
          const r = make(w.serviceId, w.name, w.name === "invoice-paid" ? PAID : SIGNUP, 0, { event: "webhook", input: data });
          rows.push(r);
          call.run = r.id;
        }
        h.calls = [call, ...h.calls].slice(0, 20);
        changed(call.run ? [call.run] : []);
        return clone(call);
      }),
    rotate: (id, confirm) =>
      wait(() => {
        if (confirm !== nameOf("env_staging", id)) throw new ApiError(422, "Confirm the rotation", "Type the name of the service.", "confirmation_required");
      }),
  };

  function pick(what: RunQuery & { action: BulkAction; ids?: string[] }) {
    return rows.filter((r) => (what.ids ? what.ids.includes(r.id) : fits(what)(r)) && CAN[what.action].includes(r.status));
  }
}

function fail(e: Error): never {
  throw e;
}
