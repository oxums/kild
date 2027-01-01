// The in-browser automations backend (?mock=1), faithful to core/automations:
// the same states, limits, errors (what/why/fix) and live events. A run starts
// a coding task of the coding mock, so its transcript is live; a prompt that
// mentions a workflow ends in a change that waits for a person. The first
// project has automations switched on and three of them; every other one is
// empty and off, to see the starting points and what is missing.
import { ApiError } from "@/api/api";
import { nextRunsIn, zoneOr } from "@/backups/logic";
import type { CodingApi } from "@/coding/api";
import { mockCoding, type MockTask } from "@/coding/mock";
import { parseCron } from "@/forms/cron";
import { jsonBytes, parseJsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { covered } from "@/notify/logic";
import { MOCK_EVENT_TYPES } from "@/notify/webhooks/mock";
import { mergeDefs } from "@/settings/store";
import type { ResolvedSetting } from "@/settings/types";
import type { Automation, AutomationInput, AutomationProblem, AutomationRun, AutomationSaved, AutomationStart, AutomationsApi, AutomationTrigger, WebhookEventType } from "./api";

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const SWITCH = "automations.enabled";
const RECENT = 20; // automations.recent
const BUDGET = 10; // automations.budget.default_usd
const NO_TRIGGER = ["webhook.test", "environment.deleted", "preview.removed", "preview.approval_needed"];

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = (t: number) => new Date(t).toISOString();
const rid = (p: string) => `${p}_${Math.random().toString(36).slice(2, 12)}`;
const month = () => iso(Date.now()).slice(0, 7);
const secretOf = () => `whsec_mock${Math.random().toString(36).slice(2, 14)}`;

const EVENTS: WebhookEventType[] = [
  ...MOCK_EVENT_TYPES.filter((e) => !NO_TRIGGER.includes(e.name) && !e.name.startsWith("automation.")).map((e) => ({ ...e, example: e.example ?? {} })),
  { name: "issue.new", group: "Errors", title: "New error", description: "A service printed an error it never printed before.", severity: "info", example: {} },
  { name: "scan.findings.new", group: "Security", title: "New vulnerabilities in running images", description: "A scan found vulnerabilities that were not there before.", severity: "warning", example: {} },
];

/** core/automations Starts, with shorter prompts. */
const STARTS: AutomationStart[] = [
  { id: "fix-deployment", name: "Fix a failed deployment", description: "Reads the build and deploy log, finds the cause and opens a fix.", triggers: [{ type: "event", events: ["deployment.failed"] }], prompt: "A deployment failed. Read its log and the code it was built from, find the cause, and fix it in this repository with the smallest change that works." },
  { id: "look-at-errors", name: "Look at a new error", description: "When your logs show an error they never showed before, looks for the cause in the code.", triggers: [{ type: "event", events: ["issue.new"] }], prompt: "A service printed an error it never printed before. Find the code that explains it and fix the cause, with a test that fails without the fix." },
  { id: "update-dependencies", name: "Update dependencies", description: "Every Monday morning: updates what can be updated safely, and runs the tests.", triggers: [{ type: "schedule", schedule: "0 9 * * 1" }], prompt: "Update this project's dependencies to their newest compatible versions, lockfile included. Run the build and the tests, and leave out an update that breaks them." },
  { id: "triage-vulnerability", name: "Triage a vulnerability", description: "When a scan of your running images finds a new vulnerability, updates what carries it.", triggers: [{ type: "event", events: ["scan.findings.new"] }], prompt: "A scan found new vulnerabilities in images built from this repository. Update what carries each one to the first version that fixes it." },
];

const invalid = (detail: string) => new ApiError(422, "Not valid", `invalid: ${detail}`, "invalid");
const conflict = (detail: string) => new ApiError(409, "Conflict", `conflict: ${detail}`, "conflict");

let instance: ReturnType<typeof createMockAutomations> | null = null;
export function mockAutomations() {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockAutomations(server, { coding: mockCoding() }));
}

/** coding: where a run's task goes; without one a run just takes a while. step: how long, in ms. */
export function createMockAutomations(server: MockServer, opts: { coding?: CodingApi; latency?: number; step?: number } = {}) {
  const { coding, latency = 160, step = 700 } = opts;
  const now = Date.now();
  const home = server.state.projects[0]?.id ?? "";
  const envs = (projectId: string) => server.state.environments.filter((e) => e.projectId === projectId);
  // The dashboard's own settings do not include it, and the mock saves only settings it knows.
  mergeDefs([{ key: SWITCH, kind: "bool", default: false, title: "Automations", description: "Lets the project's automations run.", group: "Automations", scopes: ["instance", "workspace", "project"], client: false }]);

  const list: Automation[] = [];
  const runs: AutomationRun[] = []; // newest first
  const secrets = new Map<string, string>(); // trigger id → secret

  const publish = (a: Pick<Automation, "projectId">, kind: string, id: string, body?: unknown) =>
    server.publish(`project.${a.projectId}.automations`, kind, id, body === undefined ? { case: undefined } : { case: "json", value: jsonBytes(body) }, false);
  const view = (a: Automation): Automation => {
    const next = a.enabled
      ? a.triggers.flatMap((t) => {
          const c = t.type === "schedule" ? parseCron(t.schedule ?? "") : undefined;
          return c && !("error" in c) ? nextRunsIn(c, new Date(), 1, t.timezone ?? "UTC") : [];
        })
      : [];
    return clone({ ...a, triggers: a.triggers.map((t) => (t.type === "incoming" ? { ...t, path: `/v1/automations/${a.id}/incoming/${t.id}` } : t)), nextRun: next.length ? iso(Math.min(...next.map(Number))) : undefined });
  };
  const save = (a: Automation) => {
    a.updatedAt = iso(Date.now());
    publish(a, "automation.updated", a.id, view(a));
  };
  const saveRun = (a: Automation, r: AutomationRun) => {
    const dot = a.recent.find((d) => d.id === r.id);
    if (dot) Object.assign(dot, { state: r.state, asks: r.asks });
    else a.recent = [...a.recent, { id: r.id, state: r.state, at: r.createdAt }].slice(-RECENT);
    publish(a, "automation.run.updated", r.id, r);
  };

  const find = (id: string) => {
    const a = list.find((x) => x.id === id);
    if (!a) throw new ApiError(404, "Not found", `no automation ${id} (it may have been deleted): kild automations list`, "not_found");
    return a;
  };
  const findRun = (id: string) => {
    const r = runs.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "Not found", `no automation run ${id} (runs are kept for automations.history.keep)`, "not_found");
    return r;
  };
  // The mock keeps one value per setting and drops the scope, which only the event of the write still has.
  const switched = new Map<string, boolean>(); // project id, or "" for all of them
  const send = server.publish.bind(server);
  server.publish = (topic, kind, id, payload, logged) => {
    if (kind === "config.changed" && id === SWITCH && payload?.case === "json" && payload.value) {
      const r = parseJsonBytes<ResolvedSetting>(payload.value);
      if (r.source === "default") switched.clear();
      else switched.set((r.ref?.scope === "project" && r.ref.id) || "", r.value === true);
    }
    return send(topic, kind, id, payload, logged);
  };
  const on = (projectId: string) => switched.get(projectId) ?? switched.get("") ?? projectId === home;
  const problems = (projectId: string): AutomationProblem[] =>
    on(projectId)
      ? []
      : [
          {
            code: "off",
            setting: SWITCH,
            message: `Automations are off for this project. An instance admin can turn on ${SWITCH} in Settings → Automations (kild config set ${SWITCH} true --scope project --id ${projectId}).`,
          },
        ];

  function check(a: Automation, b: AutomationInput) {
    const others = list.filter((x) => x.projectId === a.projectId && x.id !== a.id);
    if (!a.name) throw invalid('the automation needs a name, e.g. "Fix a failed deployment"');
    if (!a.prompt.trim()) throw invalid("say what the agent should do (prompt)");
    if (!/^[\w.-]+(\/[\w.-]+)+$/.test(a.workspace.repository)) throw invalid(`workspace.repository "${a.workspace.repository}": give it as owner/name, e.g. acme/web`);
    if (!(a.budgetUsd > 0)) throw invalid("budgetUsd: every automation needs a monthly budget above 0 (US dollars), e.g. 10");
    if (!a.triggers.length) throw invalid("the automation needs at least one trigger: an event, a schedule or an incoming address");
    a.triggers.forEach((t, i) => {
      if (t.type === "event" && !t.events?.length) throw invalid(`triggers[${i}]: choose at least one event, e.g. deployment.failed`);
      const bad = t.type === "event" && t.events?.find((p) => p === "*" || !EVENTS.some((e) => covered([p], e.name)));
      if (bad) throw invalid(`triggers[${i}]: "${bad}" is not an event an automation can start on. See the list with kild automations events`);
      if (t.type === "schedule") {
        const c = parseCron(t.schedule ?? "");
        if ("error" in c) throw invalid(`triggers[${i}]: ${c.error}`);
        if (t.timezone && zoneOr(t.timezone) !== t.timezone) throw invalid(`triggers[${i}]: "${t.timezone}" is not a time zone, e.g. Europe/Rome`);
      }
    });
    if (!envs(a.projectId).some((e) => e.id === a.environmentId)) throw invalid(`environmentId "${a.environmentId}" is not an environment of this project`);
    if (others.some((x) => x.name === a.name)) throw conflict(`this project already has an automation named "${a.name}": choose another name`);
    const missing = b.enabled && problems(a.projectId)[0];
    if (missing) throw invalid(`it cannot be turned on yet. ${missing.message}`);
  }

  /** The automation with b applied, checked; secrets of the addresses this made. */
  function apply(was: Automation, b: AutomationInput): AutomationSaved {
    const a = clone(was);
    if (b.name !== undefined) a.name = b.name.trim().replace(/\s+/g, " ");
    if (b.environmentId !== undefined) a.environmentId = b.environmentId;
    if (b.prompt !== undefined) a.prompt = b.prompt.trim();
    if (b.workspace) a.workspace = clone(b.workspace);
    if (b.budgetUsd !== undefined) a.budgetUsd = b.budgetUsd;
    if (b.triggers)
      a.triggers = b.triggers.map((t: AutomationTrigger, i): AutomationTrigger => {
        const old = was.triggers.find((x) => x.id === t.id);
        if (t.id && !old) throw invalid(`triggers[${i}]: this automation has no trigger ${t.id}; leave id out for a new one`);
        return { ...clone(t), path: undefined, id: old?.type === t.type ? old.id : rid("atr") };
      });
    check(a, b);
    if (b.enabled !== undefined) {
      a.paused = was.enabled && !b.enabled ? { by: "user", reason: "Turned off by hand.", at: iso(Date.now()) } : undefined;
      a.enabled = b.enabled;
    }
    a.skipped = {};
    a.version++;
    const made = a.triggers.filter((t) => t.type === "incoming" && !secrets.has(t.id!));
    return {
      automation: a,
      secrets: made.map((t) => {
        secrets.set(t.id!, secretOf());
        return { trigger: t.id!, path: `/v1/automations/${a.id}/incoming/${t.id}`, secret: secrets.get(t.id!)! };
      }),
    };
  }

  const budgetUsed = (a: Automation) => a.month.costMicros >= a.budgetUsd * 1e6;

  /** Drives a run to its end: through the coding task when there is one. */
  async function drive(a: Automation, r: AutomationRun) {
    const alive = () => runs.includes(r) && (r.state === "running" || r.state === "held");
    await sleep(step);
    if (!alive()) return;
    let end: Pick<AutomationRun, "state" | "message" | "pullRequest"> = { state: "nothing", message: "The agent found nothing to change. Its transcript says why." };
    if (coding) {
      const t = await coding.create(a.environmentId, { prompt: a.prompt, repository: a.workspace.repository, baseBranch: a.workspace.baseBranch, title: a.name, headless: true, automation: { id: a.id, name: a.name, runId: r.id } } as MockTask);
      Object.assign(r, { taskId: t.id, message: "The agent is at work." });
      saveRun(a, r);
      for (;;) {
        await sleep(step);
        if (!alive()) return void coding.cancel(t.id).catch(() => {});
        const task = (await coding.get(t.id)).task;
        if ((task.state === "asking") !== !!r.asks) {
          Object.assign(r, { asks: task.state === "asking" || undefined, message: task.state === "asking" ? task.message : "The agent is at work." });
          saveRun(a, r);
          save(a);
        }
        if (task.state === "held" && r.state !== "held") {
          Object.assign(r, { state: "held", message: task.message });
          free(a, r);
        }
        if (task.state === "done") end = { state: "done", message: task.message, pullRequest: task.pullRequest };
        else if (task.state === "failed") end = { state: "failed", message: task.message };
        else if (task.state === "cancelled") end = { state: "cancelled", message: "Cancelled." };
        else continue;
        break;
      }
    }
    finish(a, r, end);
  }
  function finish(a: Automation, r: AutomationRun, end: Partial<AutomationRun>) {
    const cost = r.startedAt ? 180_000 + Math.round(Math.random() * 400_000) : 0;
    Object.assign(r, end, { asks: undefined, costMicros: cost, finishedAt: iso(Date.now()) });
    a.month.costMicros += cost;
    free(a, r);
  }
  /** Takes a run that is held or over off its place, and starts the one that waits. */
  function free(a: Automation, r: AutomationRun) {
    const wasActive = a.activeRun === r.id;
    if (wasActive) a.activeRun = undefined;
    if (a.waitingRun === r.id) a.waitingRun = undefined;
    saveRun(a, r);
    const next = wasActive && a.waitingRun ? findRun(a.waitingRun) : undefined;
    if (next) {
      Object.assign(a, { activeRun: next.id, waitingRun: undefined });
      Object.assign(next, { state: "running", message: "Starting.", startedAt: iso(Date.now()) });
      saveRun(a, next);
      void drive(a, next);
    }
    save(a);
  }

  function seed() {
    const [prod, other] = envs(home);
    if (!prod) return;
    const make = (id: string, name: string, p: Partial<Automation>, history: { state: AutomationRun["state"]; ago: number; cost?: number; cause?: Partial<AutomationRun["cause"]>; message?: string; depth?: number }[]) => {
      const a: Automation = {
        id, projectId: home, environmentId: (other ?? prod).id, name, enabled: true, triggers: [], prompt: "Find the cause and open a fix.", workspace: { repository: "acme/web" }, budgetUsd: BUDGET, runAs: "you", createdBy: "you",
        month: { month: month(), costMicros: 0, runs: history.length }, skipped: {}, recent: [], version: 1, createdAt: iso(now - 40 * D), updatedAt: iso(now - 2 * D), ...p,
      };
      for (const [i, h] of history.entries()) {
        const at = now - h.ago;
        const r: AutomationRun = {
          id: `arun_${id.slice(5)}${i}`, automationId: id, name, projectId: home, environmentId: a.environmentId, state: h.state, message: h.message, runAs: "you", attempt: 1, depth: h.depth ?? 0, costMicros: h.cost ?? 0,
          cause: { type: "event", event: "deployment.failed", title: "api failed to build", at: iso(at), ...h.cause }, createdAt: iso(at), startedAt: iso(at), finishedAt: iso(at + 4 * MIN),
          pullRequest: h.state === "done" ? { number: 400 + i, url: `https://github.com/acme/web/pull/${400 + i}`, commit: "0".repeat(40) } : undefined,
        };
        runs.unshift(r);
        a.recent.push({ id: r.id, state: r.state, at: r.createdAt });
        a.month.costMicros += r.costMicros;
      }
      list.push(a);
    };
    make("auto_mockfix", "Fix a failed deployment", { triggers: [{ id: "atr_mock1", type: "event", events: ["deployment.failed"], environments: [prod.id] }], prompt: STARTS[0]!.prompt, skipped: { busy: 2, last: iso(now - 5 * H) } }, [
      { state: "done", ago: 9 * D, cost: 610_000 },
      { state: "nothing", ago: 7 * D, cost: 190_000 },
      { state: "failed", ago: 4 * D, cost: 1_120_000, message: "The agent ran for 30 minutes, the most automations.run.timeout allows. Raise it, or ask for less at once." },
      { state: "done", ago: 2 * D, cost: 540_000 },
      { state: "done", ago: 5 * H, cost: 480_000, depth: 1, cause: { title: "web failed to start" } },
    ]);
    const weekly = { type: "schedule" as const, event: undefined, title: undefined };
    make("auto_mockdeps", "Update dependencies", { triggers: [{ id: "atr_mock2", type: "schedule", schedule: "0 9 * * 1", timezone: "Europe/Rome" }], prompt: `${STARTS[2]!.prompt} The buttons of @acme/ui come from our private registry.`, budgetUsd: 5 }, [
      { state: "done", ago: 15 * D, cost: 890_000, cause: weekly },
      { state: "done", ago: 8 * D, cost: 760_000, cause: weekly },
      { state: "nothing", ago: 1 * D, cost: 120_000, cause: weekly },
    ]);
    make("auto_mockissue", "Look at a support ticket", { enabled: false, triggers: [{ id: "atr_mock3", type: "incoming" }], prompt: "Someone reported a problem. Find out whether the code explains it, and fix it if it does.", paused: { by: "kild", reason: "It runs as Ada, who may no longer edit this environment. Someone who may edit it can turn it on again; it then runs as them.", at: iso(now - D) } }, [
      { state: "cancelled", ago: 3 * D, cost: 90_000, cause: { type: "incoming", event: undefined, title: undefined } },
    ]);
    secrets.set("atr_mock3", secretOf());
  }
  seed();

  const api: AutomationsApi = {
    list: async (projectId) => (await sleep(latency), list.filter((a) => a.projectId === projectId).map(view)),
    options: async (projectId) => {
      await sleep(latency);
      return { enabled: on(projectId), problems: problems(projectId), starts: clone(STARTS), events: clone(EVENTS), budgetUsd: BUDGET, image: "ghcr.io/example/coding:latest", protected: [".github/workflows/**", ".kild/**"] };
    },
    create: async (projectId, body) => {
      await sleep(latency);
      const at = iso(Date.now());
      const blank: Automation = { id: rid("auto"), projectId, environmentId: "", name: "", enabled: false, triggers: [], prompt: "", workspace: { repository: "" }, budgetUsd: BUDGET, runAs: "you", createdBy: "you", month: { month: month(), costMicros: 0, runs: 0 }, skipped: {}, recent: [], version: 0, createdAt: at, updatedAt: at };
      const s = apply(blank, body);
      list.push(s.automation);
      save(s.automation);
      return { automation: view(s.automation), secrets: s.secrets };
    },
    update: async ({ id, version }, body) => {
      await sleep(latency);
      const a = find(id);
      if (a.version !== version) throw new ApiError(412, "Changed since you loaded it", `The current version is "v${a.version}". Reload, reapply your change and send If-Match: "v${a.version}".`, "precondition_failed");
      const s = apply(a, body);
      const waited = a.enabled && !s.automation.enabled && a.waitingRun ? findRun(a.waitingRun) : undefined;
      Object.assign(a, s.automation, { paused: s.automation.paused });
      if (waited) finish(a, waited, { state: "cancelled", message: "The automation was turned off before this run started." });
      else save(a);
      return { automation: view(a), secrets: s.secrets };
    },
    remove: async (id, confirm) => {
      await sleep(latency);
      const a = find(id);
      if (confirm !== a.name) throw new ApiError(428, "Confirmation required", `Deleting the automation “${a.name}” and its runs cannot be undone. Repeat the request with ?confirm=${a.name} (the automation's name).`, "confirmation_required");
      list.splice(list.indexOf(a), 1);
      for (let i = runs.length - 1; i >= 0; i--) if (runs[i]!.automationId === id) runs.splice(i, 1);
      publish(a, "automation.deleted", id);
    },
    run: async (id) => {
      await sleep(latency);
      const a = find(id);
      const missing = problems(a.projectId)[0];
      if (missing) throw invalid(`it cannot run yet. ${missing.message}`);
      if (budgetUsed(a)) throw conflict(`automation "${a.name}" used all of its $${a.budgetUsd.toFixed(2)} for this month. Raise its budget, or wait until the next month (UTC)`);
      if (a.activeRun && a.waitingRun) throw conflict("one run is going and one waits; an automation does one at a time. Cancel one, or try again when the first is done");
      const at = iso(Date.now());
      const start = a.triggers.find((t) => t.type === "event" && t.events?.length);
      const e = start && EVENTS.find((x) => covered(start.events!, x.name));
      const waits = !!a.activeRun;
      const r: AutomationRun = {
        id: rid("arun"), automationId: id, name: a.name, projectId: a.projectId, environmentId: a.environmentId, state: waits ? "waiting" : "running", message: waits ? "Waiting for the run before it to finish." : "Starting.",
        cause: { type: "manual", by: "you", title: e ? `${e.title}: api` : "Started by hand", event: e?.name, trigger: start?.id, at }, runAs: "you", attempt: 1, depth: 0, costMicros: 0, createdAt: at, startedAt: waits ? undefined : at,
      };
      runs.unshift(r);
      a.month.runs++;
      if (waits) a.waitingRun = r.id;
      else a.activeRun = r.id;
      saveRun(a, r);
      save(a);
      if (!waits) void drive(a, r);
      return clone(r);
    },
    runs: async (id) => (await sleep(latency), find(id), { items: runs.filter((r) => r.automationId === id).map(clone) }),
    getRun: async (id) => (await sleep(latency), clone(findRun(id))),
    cancel: async (id) => {
      await sleep(latency);
      const r = findRun(id);
      if (!["waiting", "running", "held"].includes(r.state)) throw conflict(`the run is already over (${r.state})`);
      finish(find(r.automationId), r, { state: "cancelled", message: "Cancelled." });
      return clone(r);
    },
    secret: async (id, trigger, rotate) => {
      await sleep(latency);
      const a = find(id);
      if (!a.triggers.some((t) => t.id === trigger && t.type === "incoming")) throw new ApiError(404, "Not found", `automation "${a.name}" has no incoming address ${trigger}: kild automations show ${a.id} lists them`, "not_found");
      if (rotate) secrets.set(trigger, secretOf());
      return { trigger, path: `/v1/automations/${id}/incoming/${trigger}`, secret: secrets.get(trigger)! };
    },
  };
  return api;
}
