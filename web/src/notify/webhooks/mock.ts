// The in-browser webhooks backend (?mock=1), faithful to ./types.ts and the
// routes in core/api/ops_webhooks.go: a few webhooks with a delivery history,
// the event catalog with examples, retries on a schedule, and live events on
// project.<id> like core/webhooks emits them. A made-up event goes out every
// ui.webhooks.mock_interval.
//
// Failure paths: a URL containing "fail" answers 503, "gone" answers 410 (and
// pauses the webhook), "slow" times out; deleting without the exact name
// answers 428; a stale If-Match answers 412.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { getSetting } from "@/settings/store";
import { withFields } from "../api";
import type { WebhooksApi } from "./api";
import { effectiveFormat, etagOf, matchType, newestFirst, summaryOf, validateDraft, draftOf } from "./logic";
import { hookSetting } from "./settings";
import type { DeliveryStatus, Webhook, WebhookAttempt, WebhookDelivery, WebhookEventType, WebhookInput } from "./types";

interface Stored extends Webhook {
  secret: string;
  prevSecret?: string;
  headers: Record<string, string>;
  failedInARow: number;
}

interface State {
  hooks: Stored[];
  deliveries: WebhookDelivery[];
  next: number;
}

const S = 1000;
const M = 60 * S;
const H = 60 * M;
const D = 24 * H;
const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => (v === undefined ? v : (JSON.parse(JSON.stringify(v)) as T));
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const fail = (status: number, title: string, detail: string, code?: string) => new ApiError(status, title, detail, code);
const RETRY = [5 * S, 30 * S, 2 * M, 10 * M, 30 * M, 2 * H];

const ref = (id: string, name: string) => ({ id, name });

export const MOCK_EVENT_TYPES: WebhookEventType[] = [
  { name: "alert.firing", group: "Alerts", title: "Alert firing", description: "A monitor crossed its threshold.", severity: "critical", example: { monitor: ref("mon_1", "postgres memory"), value: "91%", threshold: "90%", project: ref("prj_1", "shop") } },
  { name: "alert.resolved", group: "Alerts", title: "Alert resolved", description: "A firing monitor is back to normal.", severity: "info", example: { monitor: ref("mon_1", "postgres memory"), firedFor: "12m", project: ref("prj_1", "shop") } },
  { name: "backup.failed", group: "Backups", title: "Backup failed", description: "A scheduled or manual backup didn't finish.", severity: "critical", example: { resource: ref("res_pg", "postgres"), error: "destination full (0b free of 50gb)" } },
  { name: "database.failover", group: "Databases", title: "Database failed over", description: "The primary of a high-availability group was lost and another member took over, by itself.", severity: "warning", example: { resource: ref("res_pg", "postgres"), from: "postgres-1", to: "postgres-2" } },
  { name: "database.ha.degraded", group: "Databases", title: "Database less protected", description: "A high-availability group lost members or voters for longer than pgha.degraded_after, or is complete again.", severity: "critical", example: { resource: ref("res_pg", "postgres"), health: "degraded" } },
  { name: "changeset.applied", group: "Changes", title: "Changes applied", description: "Staged changes became a new revision of an environment.", severity: "info", example: { revision: 42, message: "Raise web memory to 1gb", environment: ref("env_prod", "production"), author: ref("usr_1", "Ada") } },
  ...(
    [
      ["created", "Deployment created", "A deployment was queued (push, redeploy, rollback or apply).", "info"],
      ["building", "Deployment building", "The image is being built.", "info"],
      ["deploying", "Deployment deploying", "Containers are starting and health checks run.", "info"],
      ["live", "Deployment live", "A deployment is serving traffic.", "info"],
      ["failed", "Deployment failed", "A build or deploy failed.", "critical"],
      ["crashed", "Service crashed", "A running service crashed.", "critical"],
      ["removed", "Deployment removed", "A deployment was replaced or its service deleted.", "info"],
      ["cancelled", "Deployment cancelled", "Someone cancelled a deployment before it finished.", "info"],
    ] as const
  ).map(([n, title, description, severity]) => ({
    name: `deployment.${n}`,
    group: "Deployments",
    title,
    description,
    severity,
    example: {
      deployment: { id: "dep_8f2k", state: n === "created" ? "queued" : n, commit: { sha: "a1b2c3d", message: "Add billing page", author: "ada" }, createdAt: "2026-12-13T09:41:00Z" },
      project: ref("prj_1", "shop"),
      environment: ref("env_prod", "production"),
      resource: ref("res_web", "web"),
      ...(n === "live" ? { previousState: "deploying" } : {}),
    },
  })),
  ...(
    [
      ["asleep.auto", "Went to sleep by itself", "Kild put a service to sleep: no traffic, its environment's schedule, or a machine low on memory."],
      ["asleep.manual", "Put to sleep by hand", "Someone put a service or its environment to sleep."],
      ["awake.auto", "Woke up by itself", "Traffic or its environment's schedule woke a sleeping service, and it serves again."],
      ["awake.manual", "Started by hand", "Someone started a sleeping service or its environment, and it serves again."],
    ] as const
  ).map(([n, title, description]) => ({
    name: `sleep.${n}`,
    group: "Sleep",
    title,
    description,
    severity: "info" as const,
    example: {
      deployment: { id: "dep_8f2k", state: n.startsWith("asleep") ? "sleeping" : "active", message: n.startsWith("asleep") ? "Sleeping: no traffic for 10m. The next request wakes it" : "Running (woke up in 1.2s)" },
      project: ref("prj_1", "shop"),
      environment: ref("env_prod", "production"),
      resource: ref("res_web", "web"),
      previousState: n.startsWith("asleep") ? "active" : "sleeping",
    },
  })),
  { name: "environment.created", group: "Environments", title: "Environment created", description: "A new environment was added to the project.", severity: "info", example: { environment: ref("env_pr128", "pr-128"), project: ref("prj_1", "shop") } },
  { name: "environment.deleted", group: "Environments", title: "Environment deleted", description: "An environment and everything in it was deleted.", severity: "warning", example: { environment: ref("env_pr128", "pr-128"), project: ref("prj_1", "shop") } },
  { name: "timetravel.done", group: "Backups", title: "Environment went back in time", description: "An environment went back to an earlier moment, that was undone, or a copy of it as it was is open.", severity: "info", example: { environment: ref("env_prod", "production"), project: ref("prj_1", "shop") } },
  { name: "timetravel.failed", group: "Backups", title: "Going back in time failed", description: "An environment could not go back to an earlier moment. It runs as before, unless the message says otherwise.", severity: "warning", example: { environment: ref("env_prod", "production"), project: ref("prj_1", "shop") } },
  { name: "timetravel.ready", group: "Backups", title: "Ready to go back in time", description: "Every copy of an earlier moment is made and checked, and the environment waits for somebody to say when it switches.", severity: "info", example: { environment: ref("env_prod", "production"), project: ref("prj_1", "shop") } },
  { name: "timetravel.points_paused", group: "Backups", title: "Points in time missing", description: "An environment gets no points in time for now, or they don't have everything. For example because its disk is nearly full, or a machine does not answer.", severity: "warning", example: { environment: ref("env_prod", "production"), project: ref("prj_1", "shop") } },
  { name: "preview.created", group: "Previews", title: "Preview created", description: "A pull request got its own environment.", severity: "info", example: { pullRequest: { number: 128, title: "Add billing page", url: "https://github.com/example/shop/pull/128" }, environment: ref("env_pr128", "pr-128") } },
  { name: "webhook.test", group: "Webhooks", title: "Test event", description: "Sent when someone presses Send test; never sent on its own.", severity: "info", example: { message: "This is a test event from Kild.", webhook: ref("wh_1", "CI bridge"), project: ref("prj_1", "shop") } },
];

const SEND_TYPES = ["deployment.created", "deployment.building", "deployment.live", "deployment.failed", "changeset.applied", "alert.firing", "alert.resolved"];

let instance: WebhooksApi | null = null;

export function mockWebhooks(): WebhooksApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockWebhooks(server));
}

/** For tests. */
export function resetMockWebhooks() {
  instance = null;
}

const newSecret = () => `whsec_${btoa(String.fromCharCode(...crypto.getRandomValues(new Uint8Array(32))))}`;

/** How a mock endpoint answers, from words in its URL. */
function answer(url: string, body: unknown, format: string): Omit<WebhookAttempt, "n" | "at" | "url" | "requestHeaders" | "manual"> {
  const durationMs = 40 + Math.round(Math.random() * 260);
  if (/gone/.test(url)) return { durationMs, statusCode: 410, ok: false, errorCode: "gone", responseBody: "Gone", responseHeaders: { "Content-Type": "text/plain" }, error: `${hostOf(url)} answered 410 Gone: the receiver says this endpoint no longer exists, so Kild paused the webhook. Fix the URL in Edit, then Resume.` };
  if (/slow/.test(url)) return { durationMs: 15_000, ok: false, errorCode: "timeout", error: `${hostOf(url)} didn't answer within 15s (webhooks.timeout). Make the receiver answer 2xx at once and do the work in the background.` };
  if (/fail/.test(url))
    return {
      durationMs,
      statusCode: 503,
      ok: false,
      errorCode: "http",
      responseHeaders: { "Content-Type": "application/json", "Retry-After": "30" },
      responseBody: JSON.stringify({ error: "upstream unavailable", requestId: "req_9f2a" }),
      error: `${hostOf(url)} answered 503 Service Unavailable: it is up but refused the event. Check the receiver's logs (request req_9f2a); Kild retries on its schedule.`,
    };
  void body;
  return { durationMs, statusCode: format === "standard" ? 200 : 204, ok: true, responseHeaders: { "Content-Type": "application/json", "X-Request-Id": `req_${Math.random().toString(36).slice(2, 8)}` }, responseBody: format === "standard" ? JSON.stringify({ received: true }) : "" };
}

const hostOf = (url: string) => {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
};

function seed(s: MockServer): State {
  const now = Date.now();
  const project = s.state.projects[0];
  const pid = project?.id ?? "prj_none";
  const base = (id: string, name: string, url: string, extra: Partial<Stored> = {}): Stored => ({
    id,
    projectId: pid,
    name,
    url,
    events: ["*"],
    format: "auto",
    effectiveFormat: effectiveFormat("auto", url),
    paused: false,
    recent: [],
    headers: {},
    secret: newSecret(),
    failedInARow: 0,
    createdAt: iso(now - 30 * D),
    updatedAt: iso(now - 2 * D),
    ...extra,
  });
  const hooks: Stored[] = [
    base("wh_mockci", "CI bridge", "https://ci.example.com/hooks/kild", { description: "Starts the integration suite after every deploy.", events: ["deployment.*"], headers: { Authorization: "Bearer ci_9f8a7b" }, headerNames: ["Authorization"] }),
    base("wh_mockslack", "#deploys on Slack", "https://hooks.slack.com/services/T000/B000/XXXXXXXX", { events: ["deployment.live", "deployment.failed", "alert.*"] }),
    base("wh_mockpager", "Pager bridge", "https://pager.example.com/fail/kild", { events: ["alert.firing"], format: "standard", effectiveFormat: "standard" }),
  ];
  const state: State = { hooks, deliveries: [], next: 1 };
  // History: ~3 days of deliveries per webhook.
  for (const h of hooks) {
    const n = h.id === "wh_mockci" ? 60 : 24;
    for (let i = n; i > 0; i--) {
      const at = now - i * (h.id === "wh_mockci" ? 70 * M : 3 * H) - Math.round(Math.random() * 20 * M);
      const type = h.id === "wh_mockpager" ? "alert.firing" : SEND_TYPES.filter((t) => h.events.some((p) => matchType(p, t)))[i % 3] ?? "deployment.live";
      const d = makeDelivery(state, h, type, at);
      const flaky = h.id === "wh_mockci" && i % 17 === 0;
      const tries = h.id === "wh_mockpager" ? 6 : flaky ? 2 : 1;
      for (let k = 0; k < tries; k++) {
        const failNow = h.id === "wh_mockpager" || (flaky && k === 0);
        const a = attemptOf(d, h, at + (RETRY[k - 1] ?? 0), false, failNow && !h.url.includes("fail") ? `${h.url}/fail` : h.url);
        d.attempts.push(a);
      }
      d.status = d.attempts.at(-1)!.ok ? "succeeded" : "failed";
      d.updatedAt = d.attempts.at(-1)!.at;
      state.deliveries.push(d);
      record(h, d);
    }
  }
  const pager = hooks[2]!;
  Object.assign(pager, { paused: true, pausedBy: "failures", pausedReason: "Every delivery failed for 5 days (webhooks.pause.after).", pausedAt: iso(now - 6 * H), failingSince: iso(now - 5 * D - 6 * H) });
  state.deliveries.sort(newestFirst);
  return state;
}

function makeDelivery(st: State, h: Stored, type: string, at: number, test = false): WebhookDelivery {
  const data = MOCK_EVENT_TYPES.find((t) => t.name === type)?.example ?? {};
  const format = effectiveFormat(h.format, h.url);
  const body =
    format === "slack"
      ? { text: `${type} in shop`, blocks: [{ type: "section", text: { type: "mrkdwn", text: `*${type}*` } }] }
      : format === "discord"
        ? { username: "Kild", embeds: [{ title: type, color: 0x4d94f5 }] }
        : { type, timestamp: iso(at), data };
  return {
    id: `msg_${at.toString(36)}${(st.next++).toString(36)}`,
    webhookId: h.id,
    projectId: h.projectId,
    eventType: type,
    test: test || undefined,
    status: "pending",
    format,
    body,
    attempts: [],
    createdAt: iso(at),
    updatedAt: iso(at),
  };
}

function attemptOf(d: WebhookDelivery, h: Stored, at: number, manual: boolean, url = h.url): WebhookAttempt {
  const r = answer(url, d.body, d.format);
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    "User-Agent": "Kild-Webhooks/0.3",
    "webhook-id": d.id,
    "webhook-timestamp": String(Math.floor(at / 1000)),
    "webhook-signature": `v1,${btoa(d.id + at).slice(0, 43)}=${h.prevSecret ? ` v1,${btoa(at + d.id).slice(0, 43)}=` : ""}`,
  };
  for (const k of Object.keys(h.headers)) headers[k] = "••••••";
  return { n: d.attempts.length + 1, at: iso(at), manual: manual || undefined, url: h.url, requestHeaders: headers, ...r };
}

function record(h: Stored, d: WebhookDelivery) {
  const a = d.attempts.at(-1);
  if (!a || d.test) return;
  h.recent = [...h.recent, { deliveryId: d.id, ok: a.ok, statusCode: a.statusCode, at: a.at }].slice(-20);
  h.successRate = h.recent.filter((r) => r.ok).length / h.recent.length;
  if (a.ok) Object.assign(h, { failingSince: undefined, failedInARow: 0 });
  else Object.assign(h, { failingSince: h.failingSince ?? a.at, failedInARow: h.failedInARow + 1 });
}

const view = (h: Stored): Webhook => {
  const { secret: _s, prevSecret: _p, headers, failedInARow: _f, ...v } = h;
  return clone({ ...v, effectiveFormat: effectiveFormat(h.format, h.url), headerNames: Object.keys(headers).sort(), prevSecretUntil: h.prevSecret && h.prevSecretUntil && Date.parse(h.prevSecretUntil) > Date.now() ? h.prevSecretUntil : undefined });
};

export function createMockWebhooks(server: MockServer, opts: { generate?: boolean } = {}): WebhooksApi {
  const holder = server.state as typeof server.state & { webhooks?: State };
  const st = (): State => (holder.webhooks ??= seed(server));
  const save = () => server.persist();
  const emit = (projectId: string, kind: string, id: string, body: unknown) => server.publish(`project.${projectId}`, kind, id, { case: "json", value: jsonBytes(body) });
  const touch = (h: Stored) => {
    h.updatedAt = iso(Math.max(Date.now(), Date.parse(h.updatedAt) + 1));
    emit(h.projectId, "webhook.endpoint.updated", h.id, view(h));
  };
  const putD = (d: WebhookDelivery) => {
    d.updatedAt = iso(Math.max(Date.now(), Date.parse(d.updatedAt) + 1));
    emit(d.projectId, "webhook.delivery.updated", d.id, summaryOf(d));
  };
  const timers = new Map<string, ReturnType<typeof setTimeout>>();

  async function call<T>(fn: () => T | Promise<T>): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await sleep(lo + Math.random() * Math.max(0, hi - lo));
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    const r = await fn();
    save();
    return clone(r);
  }

  const find = (id: string) => {
    const h = st().hooks.find((x) => x.id === id);
    if (!h) throw fail(404, "Webhook not found", "It may have been deleted in another tab. Reload the list.", "not_found");
    return h;
  };
  const findD = (id: string) => {
    const d = st().deliveries.find((x) => x.id === id);
    if (!d) throw fail(404, "Delivery not found", "It may have been pruned (webhooks.log.retention).", "not_found");
    return d;
  };

  const validate = (input: WebhookInput, before?: Stored) => {
    const merged = { ...draftOf(before ? view(before) : undefined), ...Object.fromEntries(Object.entries(input).filter(([, v]) => v !== undefined)) } as ReturnType<typeof draftOf> & { headers: unknown };
    const errs = validateDraft({ ...merged, headers: [] }, 20);
    for (const id of input.environments ?? []) if (!server.state.environments.some((e) => e.id === id)) errs.environments = `${id} is not an environment of this project.`;
    for (const [k, v] of Object.entries(input.headers ?? {})) if (!v && !before?.headers[k]) errs.headers = `headers: ${k} has no stored value to keep; give it a value.`;
    if (Object.keys(errs).length) throw withFields(fail(422, "Check the webhook's fields", Object.values(errs).join(" "), "validation_failed"), errs);
  };

  const applyHeaders = (h: Stored, input: WebhookInput) => {
    if (!input.headers) return;
    const next: Record<string, string> = {};
    for (const [k, v] of Object.entries(input.headers)) next[k] = v || h.headers[k]!;
    h.headers = next;
  };

  /** One attempt now; schedules the next on failure (unless manual or a test). */
  const attempt = (d: WebhookDelivery, manual: boolean): WebhookDelivery => {
    const h = st().hooks.find((x) => x.id === d.webhookId);
    if (!h) return d;
    const a = h.paused && !manual && !d.test ? { ...attemptOf(d, h, Date.now(), manual), ok: false, statusCode: undefined, errorCode: "paused" as const, error: `“${h.name}” is paused, so this attempt didn't go out. Resume the webhook, then Resend failed.` } : attemptOf(d, h, Date.now(), manual);
    d.attempts.push(a);
    const auto = d.attempts.filter((x) => !x.manual).length;
    if (a.ok) Object.assign(d, { status: "succeeded" as DeliveryStatus, nextAttemptAt: undefined });
    else if (d.test || a.errorCode === "paused" || a.errorCode === "gone" || auto > RETRY.length) Object.assign(d, { status: manual && d.nextAttemptAt ? d.status : ("failed" as DeliveryStatus), nextAttemptAt: manual ? d.nextAttemptAt : undefined });
    else if (!manual) {
      const wait = RETRY[auto - 1]!;
      Object.assign(d, { status: "retrying" as DeliveryStatus, nextAttemptAt: iso(Date.now() + wait) });
      clearTimeout(timers.get(d.id));
      timers.set(d.id, setTimeout(() => (attempt(d, false), save()), wait));
    }
    if (a.errorCode === "gone" && !h.paused) Object.assign(h, { paused: true, pausedBy: "gone", pausedReason: "The endpoint answered 410 Gone.", pausedAt: a.at });
    if (!d.test) record(h, d);
    putD(d);
    touch(h);
    return d;
  };

  const send = (h: Stored, type: string) => {
    const d = makeDelivery(st(), h, type, Date.now());
    st().deliveries.unshift(d);
    putD(d);
    setTimeout(() => (attempt(d, false), save()), 600 + Math.random() * 900);
  };

  if (opts.generate !== false && typeof window !== "undefined") {
    const tick = () => {
      const every = hookSetting("ui.webhooks.mock_interval");
      setTimeout(tick, every || 10_000);
      if (!every || !server.state.signedIn) return;
      const type = SEND_TYPES[Math.floor(Math.random() * SEND_TYPES.length)]!;
      for (const h of st().hooks) if (!h.paused && h.events.some((p) => matchType(p, type))) send(h, type);
      save();
    };
    setTimeout(tick, hookSetting("ui.webhooks.mock_interval") || 10_000);
  }

  const list = (ids: Set<string>, q: Parameters<WebhooksApi["deliveries"]>[1]) => {
    const all = st().deliveries.filter((d) => ids.has(d.webhookId) && (!q.status || d.status === q.status) && (!q.eventType || matchType(q.eventType, d.eventType)));
    const from = q.after ? all.findIndex((x) => x.id === q.after) + 1 : 0;
    const limit = q.limit || 50;
    const items = all.slice(from, from + limit);
    return { items: items.map(summaryOf), next: from + limit < all.length ? items.at(-1)?.id : undefined };
  };

  return {
    eventTypes: () => call(() => MOCK_EVENT_TYPES),
    list: (projectId) => call(() => st().hooks.filter((h) => h.projectId === projectId).map(view)),
    create: (projectId, input) =>
      call(() => {
        validate(input);
        if (st().hooks.filter((h) => h.projectId === projectId).length >= 50)
          throw fail(409, "Too many webhooks", "This project already has 50 webhooks, the limit (webhooks.max_per_project); delete one or ask an admin to raise it.", "conflict");
        const now = iso(Date.now());
        const url = input.url!.trim();
        const h: Stored = {
          id: `wh_m${Date.now().toString(36)}${(st().next++).toString(36)}`,
          projectId,
          name: input.name!.trim(),
          url,
          description: input.description || undefined,
          events: input.events!,
          environments: input.environments?.length ? input.environments : undefined,
          format: input.format ?? "auto",
          effectiveFormat: effectiveFormat(input.format ?? "auto", url),
          paused: false,
          recent: [],
          headers: {},
          secret: input.secret || newSecret(),
          failedInARow: 0,
          createdAt: now,
          updatedAt: now,
        };
        applyHeaders(h, input);
        st().hooks.push(h);
        emit(projectId, "webhook.endpoint.updated", h.id, view(h));
        return { webhook: view(h), secret: h.secret };
      }),
    get: (id) => call(() => view(find(id))),
    update: (id, patch, etag) =>
      call(() => {
        const h = find(id);
        if (etag && etag !== etagOf(h)) throw fail(412, "Someone changed this webhook", "It was changed (maybe in another tab) after you opened it. Close the editor and open it again to see the latest version, then redo your change.", "precondition_failed");
        if (patch.secret !== undefined) throw fail(422, "secret cannot be set on update", "Use Rotate secret instead.", "validation_failed");
        validate(patch, h);
        const { headers: _h, ...rest } = patch;
        Object.assign(h, Object.fromEntries(Object.entries(rest).filter(([, v]) => v !== undefined)));
        if (patch.url) h.url = patch.url.trim();
        if (patch.environments) h.environments = patch.environments.length ? patch.environments : undefined;
        applyHeaders(h, patch);
        touch(h);
        return view(h);
      }),
    remove: (id, confirm) =>
      call(() => {
        const h = find(id);
        if (confirm !== h.name) throw fail(428, "Confirmation required", `Deleting webhook “${h.name}”: repeat the request with ?confirm=${h.name} (the webhook's name).`, "confirmation_required");
        st().hooks = st().hooks.filter((x) => x.id !== id);
        emit(h.projectId, "webhook.endpoint.deleted", id, { id, projectId: h.projectId });
      }),
    rotateSecret: (id) =>
      call(() => {
        const h = find(id);
        Object.assign(h, { prevSecret: h.secret, prevSecretUntil: iso(Date.now() + D), secret: newSecret() });
        touch(h);
        return { webhook: view(h), secret: h.secret };
      }),
    revealSecret: (id) =>
      call(() => {
        const h = find(id);
        const prev = h.prevSecret && h.prevSecretUntil && Date.parse(h.prevSecretUntil) > Date.now();
        return { secret: h.secret, previous: prev ? h.prevSecret : undefined, previousExpires: prev ? h.prevSecretUntil : undefined };
      }),
    pause: (id, reason) =>
      call(() => {
        const h = find(id);
        Object.assign(h, { paused: true, pausedBy: "user", pausedReason: reason?.trim() || "paused by hand", pausedAt: iso(Date.now()) });
        touch(h);
        return view(h);
      }),
    resume: (id) =>
      call(() => {
        const h = find(id);
        Object.assign(h, { paused: false, pausedBy: undefined, pausedReason: undefined, pausedAt: undefined, failingSince: undefined, failedInARow: 0 });
        touch(h);
        return view(h);
      }),
    test: (id) =>
      call(async () => {
        const h = find(id);
        const d = makeDelivery(st(), h, "webhook.test", Date.now(), true);
        st().deliveries.unshift(d);
        putD(d);
        await sleep(answer(h.url, null, "standard").durationMs > 10_000 ? 1500 : 250);
        return attempt(d, true);
      }),
    resendFailed: (id, since) =>
      call(() => {
        find(id);
        const t = Date.parse(since);
        const ds = st().deliveries.filter((d) => d.webhookId === id && d.status === "failed" && !d.test && Date.parse(d.createdAt) >= t).slice(0, 1000);
        for (const d of ds) {
          Object.assign(d, { status: "pending" as DeliveryStatus, nextAttemptAt: iso(Date.now() + 800) });
          putD(d);
          setTimeout(() => (attempt(d, false), save()), 800 + Math.random() * 1500);
        }
        return { queued: ds.length };
      }),
    deliveries: (scope, q) =>
      call(() => {
        if ("webhookId" in scope) return list(new Set([find(scope.webhookId).id]), q);
        return list(new Set(st().hooks.filter((h) => h.projectId === scope.projectId).map((h) => h.id)), q);
      }),
    delivery: (id) => call(() => findD(id)),
    redeliver: (id) =>
      call(async () => {
        const d = findD(id);
        await sleep(200);
        return attempt(d, true);
      }),
  };
}
